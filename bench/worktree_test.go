package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func initTempGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	mustGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Bench Test",
			"GIT_AUTHOR_EMAIL=bench@example.com",
			"GIT_COMMITTER_NAME=Bench Test",
			"GIT_COMMITTER_EMAIL=bench@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	mustGit("init")
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit("add", "hello.txt")
	mustGit("commit", "-m", "initial commit")
	return dir
}

func TestCreateTempWorktreeIsolationAndCleanup(t *testing.T) {
	repo := initTempGitRepo(t)

	wt, err := CreateTempWorktree(repo, "HEAD")
	if err != nil {
		t.Fatalf("CreateTempWorktree: %v", err)
	}
	if len(wt.GitSHA) < 7 {
		t.Fatalf("expected resolved git SHA, got %q", wt.GitSHA)
	}
	wtPath := wt.WorktreeDir

	// Mutate file inside worktree and verify parent repo stays untouched.
	if err := os.WriteFile(filepath.Join(wtPath, "hello.txt"), []byte("mutated in worktree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	origBytes, err := os.ReadFile(filepath.Join(repo, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(origBytes) != "hello world\n" {
		t.Fatalf("parent repo was mutated: %q", string(origBytes))
	}

	diffStat, err := wt.DiffStat()
	if err != nil {
		t.Fatalf("DiffStat: %v", err)
	}
	if !strings.Contains(diffStat, "hello.txt") {
		t.Fatalf("expected hello.txt in diffStat, got %q", diffStat)
	}

	status, err := wt.StatusShort()
	if err != nil {
		t.Fatalf("StatusShort: %v", err)
	}
	if !strings.Contains(status, "M hello.txt") {
		t.Fatalf("expected modified hello.txt in status, got %q", status)
	}

	wt.Cleanup()
	// Idempotent second cleanup must not fail.
	wt.Cleanup()

	if _, err := os.Stat(wtPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected worktree dir %s to be deleted after cleanup", wtPath)
	}
	wtList, err := runGit(repo, "worktree", "list")
	if err != nil {
		t.Fatalf("git worktree list: %v", err)
	}
	if strings.Contains(wtList, wtPath) {
		t.Fatalf("expected worktree %s to be pruned from git worktree list:\n%s", wtPath, wtList)
	}
}

func TestParseAgyStreamJSONAndArmCompliance(t *testing.T) {
	ndjson := strings.Join([]string{
		`warning: non-json stderr/stdout noise line`,
		`{"event":"init","conversation_id":"conv-123","init":{"model":"gemini-4-neon-low","cwd":"/tmp/wt"}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":1,"state":"DONE","step_type":"agent_response","duration_seconds":2.1,"usage":{"input_tokens":10000,"output_tokens":150,"thinking_tokens":100,"cache_read_tokens":0,"total_tokens":10150}}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":2,"state":"DONE","step_type":"tool","duration_seconds":0.3,"tool_name":"call_mcp_tool","tool_info":{"name":"call_mcp_tool","parameters":{"ServerName":"code-mode","ToolName":"code_read"}}}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":3,"state":"DONE","step_type":"tool","duration_seconds":0.2,"tool_name":"edit_file","tool_info":{"name":"edit_file"}}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-123","step_index":4,"state":"DONE","step_type":"agent_response","duration_seconds":1.4,"usage":{"input_tokens":2000,"output_tokens":50,"thinking_tokens":20,"cache_read_tokens":9500,"total_tokens":2050}}}`,
		`{"event":"result","result":{"conversation_id":"conv-123","status":"SUCCESS","response":"fixed","duration_seconds":4.2,"num_turns":1,"usage":{"input_tokens":12000,"output_tokens":200,"thinking_tokens":120,"cache_read_tokens":9500,"total_tokens":12200}}}`,
	}, "\n")

	mNative, err := ParseAgyStreamJSON([]byte(ndjson), "native")
	if err != nil {
		t.Fatalf("ParseAgyStreamJSON(native): %v", err)
	}
	if mNative.ConversationID != "conv-123" || mNative.ReportedModel != "gemini-4-neon-low" {
		t.Fatalf("unexpected metadata: %+v", mNative)
	}
	if mNative.LLMSteps != 2 || mNative.ToolCalls != 2 || mNative.CodeModeToolCalls != 1 || mNative.NativeToolCalls != 1 {
		t.Fatalf("unexpected step/tool counts: %+v", mNative)
	}
	if mNative.InputTokens != 12000 || mNative.CacheReadTokens != 9500 || mNative.TotalPromptTokens != 21500 || mNative.OutputTokens != 200 || mNative.ThinkingTokens != 120 {
		t.Fatalf("unexpected token counts: %+v", mNative)
	}
	if mNative.AgentDurationSeconds < 3.49 || mNative.AgentDurationSeconds > 3.51 {
		t.Fatalf("unexpected AgentDurationSeconds: %v", mNative.AgentDurationSeconds)
	}
	if mNative.ToolDurationSeconds < 0.49 || mNative.ToolDurationSeconds > 0.51 {
		t.Fatalf("unexpected ToolDurationSeconds: %v", mNative.ToolDurationSeconds)
	}
	if mNative.CodeModeToolDurationSeconds < 0.29 || mNative.CodeModeToolDurationSeconds > 0.31 || mNative.NativeToolDurationSeconds < 0.19 || mNative.NativeToolDurationSeconds > 0.21 {
		t.Fatalf("unexpected split tool durations: cm=%v nat=%v", mNative.CodeModeToolDurationSeconds, mNative.NativeToolDurationSeconds)
	}
	if len(mNative.ArmViolations) != 1 {
		t.Fatalf("expected 1 violation when native arm calls code-mode, got %v", mNative.ArmViolations)
	}

	mCM, err := ParseAgyStreamJSON([]byte(ndjson), "codemode")
	if err != nil {
		t.Fatalf("ParseAgyStreamJSON(codemode): %v", err)
	}
	if len(mCM.ArmViolations) != 1 {
		t.Fatalf("expected 1 violation when codemode arm calls native edit_file, got %v", mCM.ArmViolations)
	}
}

func TestParseAgyStreamJSONEdgeCases(t *testing.T) {
	ndjson := strings.Join([]string{
		`not json at all`,
		`{malformed json`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"RUNNING","step_type":"tool","tool_name":"read_file"}}`,
		// ToolInfo.Name fallback for native tool.
		`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"tool","tool_info":{"name":"read_file"}}}`,
		// Duplicate StepIndex for completed tool must be ignored.
		`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"tool","tool_name":"read_file"}}`,
		// ToolInfo.Name fallback for call_mcp_tool with populated ServerName and ToolName.
		`{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"tool","tool_info":{"name":"call_mcp_tool","parameters":{"ServerName":"code-mode","ToolName":"code_exec"}}}}`,
		// Duplicate StepIndex for MCP tool must be ignored.
		`{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"tool","tool_name":"call_mcp_tool","tool_info":{"name":"call_mcp_tool","parameters":{"ServerName":"code-mode","ToolName":"code_exec"}}}}`,
		// call_mcp_tool with empty ToolName parameter.
		`{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"tool","tool_name":"call_mcp_tool","tool_info":{"name":"call_mcp_tool","parameters":{"ServerName":"other-srv","ToolName":""}}}}`,
		// Completed agent_response step.
		`{"event":"step_update","step_update":{"step_index":4,"state":"DONE","step_type":"agent_response","usage":{"input_tokens":100,"output_tokens":20}}}`,
	}, "\n")

	m, err := ParseAgyStreamJSON([]byte(ndjson), "codemode")
	if err != nil {
		t.Fatalf("ParseAgyStreamJSON: %v", err)
	}
	if m.LLMSteps != 1 {
		t.Fatalf("expected 1 LLM step, got %d", m.LLMSteps)
	}
	if m.ToolCalls != 3 || m.NativeToolCalls != 1 || m.CodeModeToolCalls != 1 || m.OtherMCPToolCalls != 1 {
		t.Fatalf("unexpected tool counts: %+v", m)
	}
	wantTools := []string{"read_file", "mcp:code-mode/code_exec", "mcp:other-srv/"}
	if !reflect.DeepEqual(m.ToolNames, wantTools) {
		t.Fatalf("ToolNames = %v, want %v", m.ToolNames, wantTools)
	}
}

func TestStreamProgressTeeLiveOutputOrderAndEdgeCases(t *testing.T) {
	lines := []string{
		`noise line`,
		`{bad json`,
		`{"event":"init","conversation_id":"conv-1","init":{"model":"gemini-4"}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"RUNNING","step_type":"agent_response"}}`,
		`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response"}}`,
		`{"event":"step_update","step_update":{"step_index":2,"state":"RUNNING","step_type":"tool","tool_name":"read_file"}}`,
		// ToolInfo.Name fallback when tool_name is empty.
		`{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"tool","tool_info":{"name":"read_file"}}}`,
		// Duplicate StepIndex must not emit twice.
		`{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"tool","tool_name":"read_file"}}`,
		// MCP tool with ToolName -> mcp:<tool>.
		`{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"tool","tool_info":{"name":"call_mcp_tool","parameters":{"ServerName":"code-mode","ToolName":"code_read"}}}}`,
		// MCP tool with empty ToolName -> falls back to call_mcp_tool.
		`{"event":"step_update","step_update":{"step_index":4,"state":"DONE","step_type":"tool","tool_name":"call_mcp_tool","tool_info":{"name":"call_mcp_tool","parameters":{"ServerName":"code-mode","ToolName":""}}}}`,
		`{"event":"step_update","step_update":{"step_index":5,"state":"DONE","step_type":"agent_response"}}`,
	}
	payload := strings.Join(lines, "\n") + "\n"

	var dst, prog bytes.Buffer
	// Zero-value decoder on streamProgressTee must work without a constructor.
	tee := &streamProgressTee{
		dst:      &dst,
		progress: &prog,
		prefix:   "[1/2] arm=codemode",
		started:  time.Now(),
	}

	// Write in small chunks to exercise line buffering across Write calls.
	for i := 0; i < len(payload); i += 37 {
		end := min(i+37, len(payload))
		if _, err := tee.Write([]byte(payload[i:end])); err != nil {
			t.Fatalf("tee.Write: %v", err)
		}
	}

	if dst.String() != payload {
		t.Fatalf("dst did not receive full unmodified stream")
	}

	gotLines := strings.Split(strings.TrimSpace(prog.String()), "\n")
	wantPrefixes := []string{
		"[1/2] arm=codemode step=1 done (",
		"[1/2] arm=codemode tool=read_file (",
		"[1/2] arm=codemode tool=mcp:code_read (",
		"[1/2] arm=codemode tool=call_mcp_tool (",
		"[1/2] arm=codemode step=2 done (",
	}
	if len(gotLines) != len(wantPrefixes) {
		t.Fatalf("got %d progress lines, want %d:\n%s", len(gotLines), len(wantPrefixes), prog.String())
	}
	for i, want := range wantPrefixes {
		if !strings.HasPrefix(gotLines[i], want) {
			t.Errorf("line %d = %q, want prefix %q", i, gotLines[i], want)
		}
	}

	// Verify progress == nil fast path does not panic or decode.
	var nilProgDst bytes.Buffer
	nilTee := &streamProgressTee{
		dst:     &nilProgDst,
		started: time.Now(),
	}
	if _, err := nilTee.Write([]byte(payload)); err != nil {
		t.Fatalf("nilTee.Write: %v", err)
	}
	if nilProgDst.String() != payload {
		t.Fatalf("nilTee dst mismatch")
	}
	if nilTee.steps != 0 || nilTee.decoder.seenTool != nil {
		t.Fatalf("expected nil progress fast path to skip decoding, got steps=%d seenTool=%v", nilTee.steps, nilTee.decoder.seenTool)
	}
}

func TestRunWorktreeABWithFakeAgyAndReport(t *testing.T) {
	repo := initTempGitRepo(t)
	fakeAgy := filepath.Join(t.TempDir(), "fake-agy.sh")
	script := `#!/bin/sh
cat > /dev/null
echo "updated" > hello.txt
echo '{"event":"init","conversation_id":"conv-mock","init":{"model":"gemini-4-neon-low","cwd":"'"$(pwd)"'"}}'
echo '{"event":"step_update","step_update":{"conversation_id":"conv-mock","step_index":1,"state":"DONE","step_type":"agent_response","duration_seconds":1.0,"usage":{"input_tokens":5000,"output_tokens":80,"thinking_tokens":40,"cache_read_tokens":1000,"total_tokens":5080}}}'
echo '{"event":"result","result":{"conversation_id":"conv-mock","status":"SUCCESS","response":"Done: updated hello.txt","duration_seconds":1.2,"num_turns":1,"usage":{"input_tokens":5000,"output_tokens":80,"thinking_tokens":40,"cache_read_tokens":1000,"total_tokens":5080}}}'
`
	if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	results, err := RunWorktreeAB(context.Background(), WorktreeBenchConfig{
		RepoPath:         repo,
		GitRef:           "HEAD",
		TaskID:           "smoke-wt",
		TaskTitle:        "Smoke test worktree",
		Prompt:           "Update hello.txt",
		VerifyCmd:        `grep -q "updated" hello.txt`,
		ExpectSubstrings: []string{"updated"},
		Arms:             []string{"native", "codemode"},
		Model:            "gemini-4-neon-low",
		Effort:           "low",
		AgyBin:           fakeAgy,
		Timeout:          30 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunWorktreeAB: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}
	for _, r := range results {
		if !r.Grade.Passed {
			t.Fatalf("expected arm %s to pass, grade=%+v err=%s", r.Arm, r.Grade, r.Error)
		}
		if r.GitSHA == "" || r.GitSHA != results[0].GitSHA {
			t.Fatalf("expected identical pinned GitSHA across arms: %+v", results)
		}
		if !strings.Contains(r.DiffStat, "hello.txt") {
			t.Fatalf("expected hello.txt diffStat on arm %s, got %q", r.Arm, r.DiffStat)
		}
	}

	// Verify parent repo stayed completely untouched.
	origBytes, err := os.ReadFile(filepath.Join(repo, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(origBytes) != "hello world\n" {
		t.Fatalf("parent repo modified unexpectedly: %q", string(origBytes))
	}

	md := FormatWorktreeABMarkdown(results)
	if !strings.Contains(md, "Git Worktree Live A/B Benchmark Report") ||
		!strings.Contains(md, "codemode vs. native") ||
		!strings.Contains(md, "Billed (1:0.05:1)") ||
		!strings.Contains(md, "Gemini 4 (1:0.05:5)") ||
		!strings.Contains(md, "Agy Time (Agent/Tool)") ||
		!strings.Contains(md, "Cache Read (Hit%)") {
		t.Fatalf("unexpected markdown report:\n%s", md)
	}
	// Hybrid arm must be rejected.
	if _, err := RunWorktreeAB(context.Background(), WorktreeBenchConfig{
		RepoPath: repo,
		Prompt:   "test",
		Arms:     []string{"hybrid"},
	}); err == nil {
		t.Fatalf("expected hybrid arm to be rejected")
	}
}

func TestMCPBenchServerWorktreeStartAndSubmit(t *testing.T) {
	bin := testServerBinary(t)
	repo := initTempGitRepo(t)
	srv := NewMCPBenchServer(bin, "")
	defer srv.Close()

	startText, isErr := callBenchTool(t, srv, "bench_start", map[string]any{
		"taskId":           "wt-mcp-test",
		"arm":              "native",
		"repoPath":         repo,
		"gitRef":           "HEAD",
		"prompt":           "Replace hello world with hi worktree in hello.txt",
		"verifyCmd":        `grep -q "hi worktree" hello.txt`,
		"expectSubstrings": []any{"hi worktree"},
	})
	if isErr {
		t.Fatalf("bench_start worktree failed: %s", startText)
	}
	var startPayload struct {
		RunID  string `json:"runId"`
		GitSHA string `json:"gitSha"`
	}
	if err := json.Unmarshal([]byte(startText), &startPayload); err != nil {
		t.Fatalf("decode start payload: %v", err)
	}
	if startPayload.RunID == "" || startPayload.GitSHA == "" {
		t.Fatalf("expected runId and gitSha, got %+v", startPayload)
	}

	_, isErr = callBenchTool(t, srv, "bench_native", map[string]any{
		"runId": startPayload.RunID,
		"tool":  "edit_file",
		"args": map[string]any{
			"path":        "hello.txt",
			"target":      "hello world",
			"replacement": "hi worktree",
		},
	})
	if isErr {
		t.Fatalf("bench_native edit_file failed")
	}

	subText, isErr := callBenchTool(t, srv, "bench_submit", map[string]any{
		"runId":  startPayload.RunID,
		"answer": "Updated hello.txt to hi worktree",
	})
	if isErr {
		t.Fatalf("bench_submit failed: %s", subText)
	}
	var rec LiveRunRecord
	if err := json.Unmarshal([]byte(subText), &rec); err != nil {
		t.Fatalf("decode submit record: %v", err)
	}
	if !rec.Grade.Passed {
		t.Fatalf("expected worktree grade PASS, got %+v", rec.Grade)
	}

	// Ensure original repo was untouched.
	origBytes, err := os.ReadFile(filepath.Join(repo, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(origBytes) != "hello world\n" {
		t.Fatalf("parent repo modified: %q", string(origBytes))
	}
}

func TestWorktreeFullPatchIncludesUntrackedFiles(t *testing.T) {
	repo := initTempGitRepo(t)
	wt, err := CreateTempWorktree(repo, "HEAD")
	if err != nil {
		t.Fatalf("CreateTempWorktree: %v", err)
	}
	defer wt.Cleanup()

	if err := os.WriteFile(filepath.Join(wt.WorktreeDir, "hello.txt"), []byte("updated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.WorktreeDir, "newfile.go"), []byte("package demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patch, err := wt.FullPatch()
	if err != nil {
		t.Fatalf("FullPatch: %v", err)
	}
	if !strings.Contains(patch, "hello.txt") || !strings.Contains(patch, "+updated") {
		t.Fatalf("expected tracked modification in patch, got:\n%s", patch)
	}
	if !strings.Contains(patch, "newfile.go") || !strings.Contains(patch, "+package demo") {
		t.Fatalf("expected untracked file in patch, got:\n%s", patch)
	}
}

func TestWorktreeArmPrompt(t *testing.T) {
	wtDir := "/tmp/my worktree/repo"
	task := "  Fix the bug in foo.go  "

	native := WorktreeArmPrompt("native", wtDir, task)
	for _, want := range []string{
		"ARM: NATIVE",
		"Do NOT call code-mode MCP",
		"Work strictly inside this isolated git worktree directory: " + wtDir,
		"Do not modify files outside " + wtDir + ".",
		"\nTASK:\nFix the bug in foo.go\n",
	} {
		if !strings.Contains(native, want) {
			t.Errorf("WorktreeArmPrompt(native) missing %q", want)
		}
	}

	codemode := WorktreeArmPrompt("codemode", wtDir, task)
	for _, want := range []string{
		"BENCHMARK ARM: CODE MODE",
		`Pass cwd: "/tmp/my worktree/repo" on every call (or on first call while reusing sessionId: "bench" for sticky cwd/warm VM).`,
		"<=8KB",
		">8KB",
		"Work strictly inside " + wtDir + "; do not modify files outside " + wtDir + ".",
		"\nTASK:\nFix the bug in foo.go\n",
	} {
		if !strings.Contains(codemode, want) {
			t.Errorf("WorktreeArmPrompt(codemode) missing %q", want)
		}
	}

	fallback := WorktreeArmPrompt("unknown", wtDir, task)
	if !strings.Contains(fallback, "Work strictly inside this isolated git worktree directory: "+wtDir) {
		t.Errorf("WorktreeArmPrompt(unknown) missing fallback worktree restriction: %q", fallback)
	}
	if !strings.Contains(fallback, "\nTASK:\nFix the bug in foo.go\n") {
		t.Errorf("WorktreeArmPrompt(unknown) missing trimmed task prompt: %q", fallback)
	}
}

func TestParseAgyStreamJSONCacheEvictionAndCompaction(t *testing.T) {
	ndjson := strings.Join([]string{
		`{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response","duration_seconds":1.0,"usage":{"input_tokens":16500,"output_tokens":100,"thinking_tokens":20,"cache_read_tokens":0,"total_tokens":16600}}}`,
		`{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"agent_response","duration_seconds":1.1,"usage":{"input_tokens":3500,"output_tokens":120,"thinking_tokens":30,"cache_read_tokens":16500,"total_tokens":3620}}}`,
		`{"event":"step_update","step_update":{"step_index":5,"state":"DONE","step_type":"agent_response","duration_seconds":1.2,"usage":{"input_tokens":6172,"output_tokens":90,"thinking_tokens":10,"cache_read_tokens":20000,"total_tokens":6262}}}`,
		// Full cache eviction: cache_read drops from 20000 -> 0 while prompt stays >= 80%.
		`{"event":"step_update","step_update":{"step_index":7,"state":"DONE","step_type":"agent_response","duration_seconds":1.3,"usage":{"input_tokens":28221,"output_tokens":110,"thinking_tokens":15,"cache_read_tokens":0,"total_tokens":28331}}}`,
		// Prompt shrink / compaction: prompt drops from 28221 -> 12000 (< 70%).
		`{"event":"step_update","step_update":{"step_index":9,"state":"DONE","step_type":"agent_response","duration_seconds":1.4,"usage":{"input_tokens":12000,"output_tokens":80,"thinking_tokens":10,"cache_read_tokens":0,"total_tokens":12080}}}`,
		`{"event":"result","result":{"status":"SUCCESS","response":"ok","usage":{"input_tokens":66393,"output_tokens":500,"thinking_tokens":85,"cache_read_tokens":36500,"total_tokens":66893}}}`,
	}, "\n")

	m, err := ParseAgyStreamJSON([]byte(ndjson), "native")
	if err != nil {
		t.Fatalf("ParseAgyStreamJSON: %v", err)
	}
	if len(m.StepUsages) != 5 {
		t.Fatalf("expected 5 step usages, got %d", len(m.StepUsages))
	}
	if m.CacheEvictionCount != 2 {
		t.Fatalf("expected 2 eviction/compaction events, got %d (%+v)", m.CacheEvictionCount, m.StepUsages)
	}
	if !reflect.DeepEqual(m.CacheEvictionSteps, []int{7, 9}) {
		t.Fatalf("expected eviction steps [7 9], got %v", m.CacheEvictionSteps)
	}
	if m.StepUsages[3].EvictionReason != "cache_drop" || m.StepUsages[4].EvictionReason != "prompt_shrink" {
		t.Fatalf("unexpected reasons: step7=%q step9=%q", m.StepUsages[3].EvictionReason, m.StepUsages[4].EvictionReason)
	}
	if m.StepUsages[0].CacheEviction || m.StepUsages[1].CacheEviction || m.StepUsages[2].CacheEviction {
		t.Fatalf("normal warmup/cache-hit steps must not be flagged: %+v", m.StepUsages[:3])
	}

	md := FormatWorktreeABMarkdown([]WorktreeRunResult{{
		RunID:        "wt-1-evict-native",
		Arm:          "native",
		ArmCompliant: true,
		Metrics:      m,
		Grade:        GradeResult{Passed: true, Score: 1.0, Details: "ok"},
	}})
	if !strings.Contains(md, "Cache Evictions / Compaction:") || !strings.Contains(md, "cache_drop") || !strings.Contains(md, "prompt_shrink") {
		t.Fatalf("expected eviction details in markdown report:\n%s", md)
	}
}

func TestGradeWorktreeTaskWithTimeout(t *testing.T) {
	dir := t.TempDir()
	start := time.Now()
	res := GradeWorktreeTaskWithTimeout(dir, "sleep 2", nil, "done", 80*time.Millisecond)
	elapsed := time.Since(start)
	if res.Passed {
		t.Fatalf("expected verifyCmd to time out, got %+v", res)
	}
	if !strings.Contains(res.Details, "verify_cmd FAIL") {
		t.Fatalf("unexpected failure details: %q", res.Details)
	}
	if elapsed >= 1*time.Second {
		t.Fatalf("expected verifyCmd timeout to return promptly (<1s), took %v", elapsed)
	}
}

func TestRunWorktreeABTimeoutKillsProcessGroup(t *testing.T) {
	repo := initTempGitRepo(t)
	fakeAgy := filepath.Join(t.TempDir(), "fake-agy-hang.sh")
	script := "#!/bin/sh\ncat > /dev/null\nsleep 2\necho done\n"
	if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	results, err := RunWorktreeAB(context.Background(), WorktreeBenchConfig{
		RepoPath: repo,
		GitRef:   "HEAD",
		TaskID:   "timeout-wt",
		Prompt:   "Hang until timeout",
		Arms:     []string{"native"},
		AgyBin:   fakeAgy,
		Timeout:  100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("RunWorktreeAB: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 result, got %d", len(results))
	}
	if results[0].Error == "" {
		t.Fatalf("expected timeout error on hung arm, got empty error")
	}
	if results[0].AgyWallMs >= 1000 {
		t.Fatalf("expected timed-out arm to terminate promptly (<1000ms), took %dms", results[0].AgyWallMs)
	}
}

func TestRunWorktreeSuiteAndReport(t *testing.T) {
	repo := initTempGitRepo(t)
	suiteDir := t.TempDir()
	promptFile := filepath.Join(suiteDir, "t2.md")
	if err := os.WriteFile(promptFile, []byte("Update hello.txt for task 2"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeAgy := filepath.Join(t.TempDir(), "fake-agy-suite.sh")
	script := `#!/bin/sh
cat > /dev/null
echo "updated" > hello.txt
echo '{"event":"init","conversation_id":"conv-suite","init":{"model":"gemini-helium-medium","cwd":"'"$(pwd)"'"}}'
echo '{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response","duration_seconds":0.5,"usage":{"input_tokens":10000,"output_tokens":100,"thinking_tokens":20,"cache_read_tokens":0,"total_tokens":10100}}}'
echo '{"event":"step_update","step_update":{"step_index":3,"state":"DONE","step_type":"agent_response","duration_seconds":0.5,"usage":{"input_tokens":12000,"output_tokens":80,"thinking_tokens":10,"cache_read_tokens":0,"total_tokens":12080}}}'
echo '{"event":"result","result":{"status":"SUCCESS","response":"updated","duration_seconds":1.0,"num_turns":1,"usage":{"input_tokens":22000,"output_tokens":180,"thinking_tokens":30,"cache_read_tokens":0,"total_tokens":22180}}}'
`
	if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	suitePath := filepath.Join(suiteDir, "suite.json")
	suiteJSON := fmt.Sprintf(`{
  "repoPath": %q,
  "label": "test-suite",
  "model": "gemini-helium-medium",
  "effort": "medium",
  "arms": ["native", "codemode"],
  "repeats": 2,
  "timeout": "1m",
  "verifyTimeout": "30s",
  "tasks": [
    {"id": "t1", "prompt": "Update hello.txt", "verifyCmd": "grep -q updated hello.txt"},
    {"id": "t2", "promptFile": "t2.md", "verifyCmd": "grep -q updated hello.txt"}
  ]
}`, repo)
	if err := os.WriteFile(suitePath, []byte(suiteJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadWorktreeSuiteConfig(suitePath)
	if err != nil {
		t.Fatalf("LoadWorktreeSuiteConfig: %v", err)
	}
	var progress bytes.Buffer
	report, err := RunWorktreeSuite(context.Background(), cfg, suiteDir, WorktreeSuiteOptions{
		AgyBin:   fakeAgy,
		Progress: &progress,
	})
	if err != nil {
		t.Fatalf("RunWorktreeSuite: %v", err)
	}
	if len(report.Results) != 8 || report.TaskCount != 2 || report.Repeats != 2 {
		t.Fatalf("unexpected suite shape: results=%d tasks=%d repeats=%d", len(report.Results), report.TaskCount, report.Repeats)
	}
	nat := report.ByArm["native"].Totals
	if nat.Runs != 4 || nat.Passed != 4 || nat.TotalPromptTokens != 88000 || nat.RawTokens != 88720 {
		t.Fatalf("unexpected native totals: %+v", nat)
	}
	if report.ByArm["native"].RawPerSuite.Mean != 44360 {
		t.Fatalf("unexpected RawPerSuite: %+v", report.ByArm["native"].RawPerSuite)
	}
	md := FormatWorktreeSuiteMarkdown(report)
	if !strings.Contains(md, "Git Worktree Suite Benchmark Report") ||
		!strings.Contains(md, "Cumulative Suite Totals") ||
		!strings.Contains(md, "Per-Repeat Suite Bundle Spread") ||
		!strings.Contains(md, "Per-Task Means") {
		t.Fatalf("unexpected suite markdown:\n%s", md)
	}

	// Duplicate task IDs must be rejected.
	if _, err := RunWorktreeSuite(context.Background(), WorktreeSuiteConfig{
		RepoPath: repo,
		Tasks: []WorktreeSuiteTask{
			{ID: "dup", Prompt: "a"},
			{ID: "dup", Prompt: "b"},
		},
	}, "", WorktreeSuiteOptions{}); err == nil {
		t.Fatalf("expected duplicate task id error")
	}
}

func TestParseAgyStreamJSONToolErrors(t *testing.T) {
	ndjson := strings.Join([]string{
		`{"event":"step_update","step_update":{"step_index":2,"state":"ERROR","step_type":"tool","tool_name":"call_mcp_tool","tool_info":{"name":"call_mcp_tool","parameters":{"ServerName":"code-mode","ToolName":"code_exec"}}}}`,
		// Duplicate ERROR event for same step index must be deduplicated.
		`{"event":"step_update","step_update":{"step_index":2,"state":"ERROR","step_type":"tool","tool_name":"call_mcp_tool","tool_info":{"name":"call_mcp_tool","parameters":{"ServerName":"code-mode","ToolName":"code_exec"}}}}`,
		`{"event":"step_update","step_update":{"step_index":4,"state":"DONE","step_type":"tool","tool_name":"call_mcp_tool","tool_info":{"name":"call_mcp_tool","parameters":{"ServerName":"code-mode","ToolName":"code_exec"}}}}`,
	}, "\n")

	m, err := ParseAgyStreamJSON([]byte(ndjson), "codemode")
	if err != nil {
		t.Fatalf("ParseAgyStreamJSON: %v", err)
	}
	if m.ToolErrors != 1 || m.ToolCalls != 1 {
		t.Fatalf("expected 1 tool error and 1 tool call, got errors=%d calls=%d names=%v", m.ToolErrors, m.ToolCalls, m.ToolNames)
	}
	if !reflect.DeepEqual(m.ToolNames, []string{"mcp:code-mode/code_exec[ERROR]", "mcp:code-mode/code_exec"}) {
		t.Fatalf("unexpected tool names: %v", m.ToolNames)
	}
	md := FormatWorktreeABMarkdown([]WorktreeRunResult{{
		RunID:        "wt-1-err-codemode",
		Arm:          "codemode",
		ArmCompliant: true,
		Metrics:      m,
		Grade:        GradeResult{Passed: true, Score: 1.0, Details: "ok"},
	}})
	if !strings.Contains(md, "- **Tool Errors:** 1") {
		t.Fatalf("expected Tool Errors in markdown report:\n%s", md)
	}
}

func TestBuildAndFormatWorktreeSuiteMixedRepeats(t *testing.T) {
	arms := []string{"native", "codemode"}
	tasks := []ResolvedSuiteTask{
		{ID: "t1", Title: "Task 1", Repeats: 1},
		{ID: "t2", Title: "Task 2", Repeats: 2},
	}
	results := []WorktreeRunResult{
		{
			RunID:        "t1-r1-native",
			TaskID:       "t1",
			Repeat:       1,
			Arm:          "native",
			ArmCompliant: true,
			DurationMs:   1000,
			Metrics:      AgyStreamMetrics{LLMSteps: 2, ToolCalls: 2, InputTokens: 1000, TotalPromptTokens: 1000, OutputTokens: 100, TotalBilledTokens: 1100},
			Grade:        GradeResult{Passed: true, Score: 1.0},
		},
		{
			RunID:        "t1-r1-codemode",
			TaskID:       "t1",
			Repeat:       1,
			Arm:          "codemode",
			ArmCompliant: true,
			DurationMs:   800,
			Metrics:      AgyStreamMetrics{LLMSteps: 1, ToolCalls: 1, InputTokens: 600, TotalPromptTokens: 600, OutputTokens: 80, TotalBilledTokens: 680},
			Grade:        GradeResult{Passed: true, Score: 1.0},
		},
		{
			RunID:        "t2-r1-native",
			TaskID:       "t2",
			Repeat:       1,
			Arm:          "native",
			ArmCompliant: true,
			DurationMs:   1500,
			Metrics:      AgyStreamMetrics{LLMSteps: 3, ToolCalls: 3, InputTokens: 1500, TotalPromptTokens: 1500, OutputTokens: 120, TotalBilledTokens: 1620},
			Grade:        GradeResult{Passed: true, Score: 1.0},
		},
		{
			RunID:        "t2-r1-codemode",
			TaskID:       "t2",
			Repeat:       1,
			Arm:          "codemode",
			ArmCompliant: true,
			DurationMs:   1100,
			Metrics:      AgyStreamMetrics{LLMSteps: 2, ToolCalls: 2, InputTokens: 900, TotalPromptTokens: 900, OutputTokens: 90, TotalBilledTokens: 990},
			Grade:        GradeResult{Passed: true, Score: 1.0},
		},
		{
			RunID:        "t2-r2-native",
			TaskID:       "t2",
			Repeat:       2,
			Arm:          "native",
			ArmCompliant: true,
			DurationMs:   1400,
			Metrics:      AgyStreamMetrics{LLMSteps: 3, ToolCalls: 3, InputTokens: 1400, TotalPromptTokens: 1400, OutputTokens: 110, TotalBilledTokens: 1510},
			Grade:        GradeResult{Passed: true, Score: 1.0},
		},
		{
			RunID:        "t2-r2-codemode",
			TaskID:       "t2",
			Repeat:       2,
			Arm:          "codemode",
			ArmCompliant: true,
			DurationMs:   1000,
			Metrics:      AgyStreamMetrics{LLMSteps: 2, ToolCalls: 2, InputTokens: 850, TotalPromptTokens: 850, OutputTokens: 85, TotalBilledTokens: 935},
			Grade:        GradeResult{Passed: true, Score: 1.0},
		},
	}

	report := BuildWorktreeSuiteReport("mixed-suite", "/tmp/repo", "1234567890abcdef", "gemini-helium-medium", "medium", arms, 2, tasks, results, "2026-01-01T00:00:00Z", "2026-01-01T00:05:00Z")
	if report.Repeats != 0 {
		t.Fatalf("expected mixed-repeat report.Repeats == 0, got %d", report.Repeats)
	}
	var zero WorktreeMetricStats
	for _, arm := range arms {
		s := report.ByArm[arm]
		if s.TotalPromptPerSuite != zero || s.RawPerSuite != zero || s.Billed95PerSuite != zero || s.Gemini4PerSuite != zero || s.DurationPerSuite != zero {
			t.Fatalf("expected zero PerSuite stats for arm %s in mixed-repeat suite, got %+v", arm, s)
		}
	}

	md := FormatWorktreeSuiteMarkdown(report)
	if !strings.Contains(md, "**Tasks:** 2 | **Repeats:** mixed | **Total Runs:** 6") {
		t.Fatalf("expected mixed repeats header in markdown:\n%s", md)
	}
	if strings.Contains(md, "Per-Repeat Suite Bundle Spread") {
		t.Fatalf("did not expect Per-Repeat Suite Bundle Spread for mixed-repeat suite:\n%s", md)
	}

	// Empty task slices must preserve the default Repeats value.
	emptyReport := BuildWorktreeSuiteReport("empty-suite", "/tmp/repo", "1234567890abcdef", "gemini-helium-medium", "medium", arms, 3, nil, nil, "2026-01-01T00:00:00Z", "2026-01-01T00:00:01Z")
	if emptyReport.Repeats != 3 {
		t.Fatalf("expected empty task suite to preserve default Repeats=3, got %d", emptyReport.Repeats)
	}
}

func TestFormatWorktreeSuiteMarkdownSkipsZeroPerSuiteSpread(t *testing.T) {
	// Simulates a legacy saved JSON report or hand-built struct with Repeats > 1
	// and all zero *PerSuite metric structs.
	report := &WorktreeSuiteReport{
		Label:     "legacy-mixed",
		RepoPath:  "/tmp/repo",
		GitSHA:    "abcdef123456",
		Model:     "gemini-helium-medium",
		Effort:    "medium",
		Arms:      []string{"native", "codemode"},
		Repeats:   2,
		TaskCount: 2,
		Results: []WorktreeRunResult{
			{
				RunID:        "t1-r1-native",
				TaskID:       "t1",
				Repeat:       1,
				Arm:          "native",
				ArmCompliant: true,
				DurationMs:   1000,
				Metrics:      AgyStreamMetrics{InputTokens: 1000, TotalPromptTokens: 1000, OutputTokens: 100, TotalBilledTokens: 1100},
				Grade:        GradeResult{Passed: true, Score: 1.0},
			},
		},
		ByArm: map[string]WorktreeSuiteArmSummary{
			"native": {
				Totals: WorktreeArmAggregate{Arm: "native", Runs: 1, Passed: 1, Compliant: 1, InputTokens: 1000, TotalPromptTokens: 1000, OutputTokens: 100, RawTokens: 1100, DurationSeconds: 1.0},
			},
			"codemode": {
				Totals: WorktreeArmAggregate{Arm: "codemode"},
			},
		},
	}

	md := FormatWorktreeSuiteMarkdown(report)
	if !strings.Contains(md, "**Tasks:** 2 | **Repeats:** 2 | **Total Runs:** 1") {
		t.Fatalf("expected Repeats: 2 in header:\n%s", md)
	}
	if strings.Contains(md, "Per-Repeat Suite Bundle Spread") {
		t.Fatalf("expected spread table to be skipped when all PerSuite stats are zero:\n%s", md)
	}
}

func TestFormatWorktreeSuiteMarkdownAlerts(t *testing.T) {
	arms := []string{"native", "codemode"}
	tasks := []ResolvedSuiteTask{
		{ID: "t1", Title: "Task 1", Repeats: 1},
	}
	results := []WorktreeRunResult{
		{
			RunID:        "t1-r1-native",
			TaskID:       "t1",
			Repeat:       1,
			Arm:          "native",
			ArmCompliant: true,
			DurationMs:   2000,
			Metrics: AgyStreamMetrics{
				LLMSteps:           4,
				ToolCalls:          3,
				InputTokens:        2000,
				TotalPromptTokens:  2000,
				OutputTokens:       200,
				TotalBilledTokens:  2200,
				CacheEvictionCount: 2,
				CacheEvictionSteps: []int{2, 4},
			},
			Grade: GradeResult{Passed: true, Score: 1.0},
		},
		{
			RunID:        "t1-r1-codemode",
			TaskID:       "t1",
			Repeat:       1,
			Arm:          "codemode",
			ArmCompliant: true,
			DurationMs:   1500,
			Metrics: AgyStreamMetrics{
				LLMSteps:          2,
				ToolCalls:         2,
				InputTokens:       1200,
				TotalPromptTokens: 1200,
				OutputTokens:      150,
				TotalBilledTokens: 1350,
				ToolErrors:        3,
			},
			Grade: GradeResult{Passed: true, Score: 1.0},
		},
	}

	report := BuildWorktreeSuiteReport("alerts-suite", "/tmp/repo", "deadbeef0123", "gemini-helium-medium", "medium", arms, 1, tasks, results, "2026-01-01T00:00:00Z", "2026-01-01T00:01:00Z")
	md := FormatWorktreeSuiteMarkdown(report)

	if !strings.Contains(md, "## Cache Eviction / Compaction Alerts") ||
		!strings.Contains(md, "- `t1-r1-native` (`native`): 2 event(s) at step(s) [2 4]") {
		t.Fatalf("expected cache eviction alerts section in markdown:\n%s", md)
	}
	if !strings.Contains(md, "## Tool Error Alerts") ||
		!strings.Contains(md, "- `t1-r1-codemode` (`codemode`): 3 tool error(s)") {
		t.Fatalf("expected tool error alerts section in markdown:\n%s", md)
	}
}
