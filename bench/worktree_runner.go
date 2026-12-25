package bench

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// WorktreeBenchConfig configures an automated apples-to-apples A/B benchmark
// running the same model, effort, commit SHA, and prompt across isolated temporary
// git worktrees via the `agy` CLI (`--output-format stream-json`).
type WorktreeBenchConfig struct {
	RepoPath         string
	GitRef           string
	TaskID           string
	TaskTitle        string
	Prompt           string
	VerifyCmd        string
	ExpectSubstrings []string
	Arms             []string
	Model            string
	Effort           string
	Label            string
	AgyBin           string
	Timeout          time.Duration
	ExtraAgyArgs     []string
	PatchDir         string    // Optional directory to save each arm's unified patch & final response
	Progress         io.Writer // Optional writer for live per-arm progress lines (e.g. os.Stderr)
}

// AgyStreamMetrics captures exact model-billed token usage and tool-call telemetry
// parsed from `agy --output-format stream-json` NDJSON output.
type AgyStreamMetrics struct {
	ConversationID    string   `json:"conversationId,omitempty"`
	ReportedModel     string   `json:"reportedModel,omitempty"`
	Status            string   `json:"status"`
	Response          string   `json:"-"`
	DurationSeconds   float64  `json:"durationSeconds"`
	NumTurns          int      `json:"numTurns"`
	LLMSteps          int      `json:"llmSteps"`
	InputTokens       int      `json:"inputTokens"`
	CacheReadTokens   int      `json:"cacheReadTokens"`
	TotalPromptTokens int      `json:"totalPromptTokens"`
	OutputTokens      int      `json:"outputTokens"`
	ThinkingTokens    int      `json:"thinkingTokens"`
	TotalBilledTokens int      `json:"totalBilledTokens"`
	ToolCalls         int      `json:"toolCalls"`
	NativeToolCalls   int      `json:"nativeToolCalls"`
	CodeModeToolCalls int      `json:"codeModeToolCalls"`
	OtherMCPToolCalls int      `json:"otherMcpToolCalls"`
	ToolNames         []string `json:"toolNames,omitempty"`
	ArmViolations     []string `json:"armViolations,omitempty"`
}

// WorktreeRunResult records one arm's complete apples-to-apples worktree run.
type WorktreeRunResult struct {
	RunID              string           `json:"runId"`
	Label              string           `json:"label,omitempty"`
	RepoPath           string           `json:"repoPath"`
	GitSHA             string           `json:"gitSha"`
	TaskID             string           `json:"taskId"`
	TaskTitle          string           `json:"taskTitle,omitempty"`
	Arm                string           `json:"arm"`
	Model              string           `json:"model"`
	Effort             string           `json:"effort"`
	StartedAt          string           `json:"startedAt"`
	CompletedAt        string           `json:"completedAt"`
	DurationMs         int64            `json:"durationMs"`
	ArmCompliant       bool             `json:"armCompliant"`
	Metrics            AgyStreamMetrics `json:"metrics"`
	Grade              GradeResult      `json:"grade"`
	DiffStat           string           `json:"diffStat,omitempty"`
	StatusShort        string           `json:"statusShort,omitempty"`
	PatchFile          string           `json:"patchFile,omitempty"`
	ResponseFile       string           `json:"responseFile,omitempty"`
	FinalAnswerPreview string           `json:"finalAnswerPreview,omitempty"`
	Error              string           `json:"error,omitempty"`
}

// WorktreeArmPrompt wraps the task prompt with explicit, fair per-arm tool rules
// and pins the working directory to the isolated detached worktree path.
func WorktreeArmPrompt(arm, worktreeDir, taskPrompt string) string {
	var policy string
	switch arm {
	case "native":
		policy = fmt.Sprintf(`BENCHMARK OVERRIDE — ARM: NATIVE (NON-CODEMODE) BASELINE
For this controlled benchmark run, ignore any global preference to use code-mode MCP.
STRICT RULES:
- Do NOT call code-mode MCP (code_read, code_exec, code_api) or any MCP server tools.
- Solve the task using ONLY standard native tools (read_file, view_file, grep_search, find_by_name, list_dir, edit_file, replace_file_content, multi_replace_file_content, write_file, write_to_file, run_command).
- Work strictly inside this isolated git worktree directory: %s
- Do not modify files outside %s.`, worktreeDir, worktreeDir)
	case "hybrid":
		policy = fmt.Sprintf(`BENCHMARK ARM: HYBRID CODE MODE
STRICT RULES:
- Use code-mode MCP code_read (passing cwd: %q on first call; Goja ES6 — always call fs.*, no top-level await/import) for 3+ files, repo discovery/audits, cross-file grep/grepFn/findSymbol/callers, large files (fs.readSmart/fs.symbols/fs.readFn), and read-only git inspection; batch discovery into 1-2 scripts with compact file:line output (stay <=9600B stdout to avoid truncation; use fs.readMany only for <=8KB or JS filtering, and split >8KB full files into parallel code_read calls in the SAME turn).
- Core code_read APIs: fs.glob(pat?, opts?), fs.list(dir?, opts?), fs.exists(path), fs.callers(sym, glob?, opts?), fs.findSymbol(sym, glob?, opts?), fs.grepFn(re, glob?, opts?), fs.grepMany(pats, globOrDir?, opts?), fs.symbols(path), fs.readFn(path, symOrArr, maxLines?), fs.readFnAt(path, line, maxLines?), fs.readLines(path, start?, end?) (numbers whole file if start/end omitted), fs.readSmart(pathOrArr, opts?), fs.read(path, start?, end?). Return objects directly (no JSON.stringify null,2).
- Use native read_file only for 1-2 small known files, native edit_file/write_file for 1-9 file edits, native run_command for builds/tests, and code_exec (diffMode:'stat') only for 10+ file bulk refactors.
- Work strictly inside this isolated git worktree directory: %s
- Do not modify files outside %s.`, worktreeDir, worktreeDir, worktreeDir)
	case "codemode":
		policy = fmt.Sprintf(`BENCHMARK ARM: CODE MODE
STRICT RULES:
- Use code-mode MCP (pass cwd: %q on first call; Goja ES6 — always call fs.*, no top-level await/import).
- Do NOT use native file-reading/search/editing tools (read_file, view_file, grep_search, find_by_name, list_dir, edit_file, write_file).
- Core code_read APIs (prefer built-in AST/scanner helpers over hand-rolling regex parsers): fs.glob(pat?, opts?), fs.list(dir?, opts?), fs.exists(path), fs.callers(sym, glob?, opts?) (->[{file,caller,receiver?,startLine,endLine,hitLines,snippets,text?}]), fs.findSymbol(sym, glob?, opts?), fs.grepFn(re, glob?, opts?), fs.grepMany(pats, globOrDir?, opts?) (->[{pattern,count,hits:[{file,line,text}]}]; grep/grepMany/grepFn support {ignore,ignoreCase:true,flags}), fs.symbols(path), fs.readFn(path, symOrArr, maxLines?), fs.readFnAt(path, line, maxLines?), fs.readLines(path, start?, end?) (numbered string; omit start/end for whole file — never hand-number), fs.readSmart(pathOrArr, opts?), fs.read(path, start?, end?) (string).
- fs.callers already skips comments/definitions and returns exact enclosing startLine..endLine, hitLines, and snippets — do not duplicate it with fs.grepMany on the same symbols. Return objects directly (never JSON.stringify(..., null, 2)). Keep each call <=9600B: use fs.readMany only for <=8KB or JS filtering; for >8KB of known full files, send parallel code_read calls in the SAME turn (each gets ~9.6KB; avoid outputId paging). Batch discovery + targeted fs.readLines/fs.readFn reads into 1 turn when possible.
- Apply edits with code_exec (diffMode:'stat'), passing new Go/backtick/multiline files via files:[{path,content}] or vars + fs.write (never JS template literals/String.raw), using unique surrounding context, fs.replaceAll(pathOrPaths, old, new, {wholeWord:true}) for single- or multi-file renames (accepts an array of paths and skips non-matching files by default), or fs.editLines so edits match cleanly. For cross-file renames/refactors, batch discovery into 1 code_read (fs.grep/fs.grepMany default 200 hits), then run fs.replaceAll(paths, old, new, {wholeWord:true}) + sh.check(verifyCmd) together in ONE code_exec (diffMode:'stat') turn (sh.* auto-commits staged edits). For complex 40KB+ hand-written edits, split production + test edits (or preview with dryRun:true). Verify with sh.check(cmdString, optsOrRe?) (single shell command string, not an args array; exposes non-enumerable .stdout/.stderr/.output/.out; print every .ok/.code; do not re-run the same tests in run_command once passed). Note: linked/detached worktrees store .git outside the worktree, so use run_command if you need git status/diff.
- Work strictly inside this isolated git worktree directory: %s
- Do not modify files outside %s.`, worktreeDir, worktreeDir, worktreeDir)
	default:
		policy = fmt.Sprintf("Work strictly inside this isolated git worktree directory: %s", worktreeDir)
	}

	return policy + "\n\n---\nTASK:\n" + strings.TrimSpace(taskPrompt) + "\n"
}

type agyStreamEnvelope struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	Init           *struct {
		Model string `json:"model"`
		Cwd   string `json:"cwd"`
	} `json:"init"`
	StepUpdate *struct {
		ConversationID  string  `json:"conversation_id"`
		StepIndex       int     `json:"step_index"`
		State           string  `json:"state"`
		StepType        string  `json:"step_type"`
		ToolName        string  `json:"tool_name"`
		DurationSeconds float64 `json:"duration_seconds"`
		ToolInfo        *struct {
			Name       string         `json:"name"`
			Parameters map[string]any `json:"parameters"`
			Output     string         `json:"output"`
		} `json:"tool_info"`
		Usage *agyUsagePayload `json:"usage"`
	} `json:"step_update"`
	Result *struct {
		ConversationID  string           `json:"conversation_id"`
		Status          string           `json:"status"`
		Response        string           `json:"response"`
		DurationSeconds float64          `json:"duration_seconds"`
		NumTurns        int              `json:"num_turns"`
		Usage           *agyUsagePayload `json:"usage"`
	} `json:"result"`
}

type agyUsagePayload struct {
	InputTokens     int `json:"input_tokens"`
	OutputTokens    int `json:"output_tokens"`
	ThinkingTokens  int `json:"thinking_tokens"`
	CacheReadTokens int `json:"cache_read_tokens"`
	TotalTokens     int `json:"total_tokens"`
}

type agyDecodedStep struct {
	AgentResponseDone bool
	ToolDone          bool
	StepIndex         int
	ToolName          string
	IsMCP             bool
	MCPServerName     string
	MCPToolName       string
	Usage             *agyUsagePayload
}

type agyStreamDecoder struct {
	seenTool map[int]bool
}

func (d *agyStreamDecoder) decodeLine(line []byte) (agyStreamEnvelope, agyDecodedStep, bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' {
		return agyStreamEnvelope{}, agyDecodedStep{}, false
	}
	var env agyStreamEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		return agyStreamEnvelope{}, agyDecodedStep{}, false
	}
	var step agyDecodedStep
	if su := env.StepUpdate; su != nil {
		step.StepIndex = su.StepIndex
		if su.StepType == "agent_response" && su.State == "DONE" {
			step.AgentResponseDone = true
			step.Usage = su.Usage
		}
		if su.StepType == "tool" && su.State == "DONE" {
			if d.seenTool == nil {
				d.seenTool = map[int]bool{}
			}
			if !d.seenTool[su.StepIndex] {
				d.seenTool[su.StepIndex] = true
				step.ToolDone = true
				toolName := su.ToolName
				if toolName == "" && su.ToolInfo != nil {
					toolName = su.ToolInfo.Name
				}
				step.ToolName = toolName
				if toolName == "call_mcp_tool" {
					step.IsMCP = true
					if su.ToolInfo != nil && su.ToolInfo.Parameters != nil {
						if s, ok := su.ToolInfo.Parameters["ServerName"].(string); ok {
							step.MCPServerName = s
						}
						if t, ok := su.ToolInfo.Parameters["ToolName"].(string); ok {
							step.MCPToolName = t
						}
					}
				}
			}
		}
	}
	return env, step, true
}

var nativeFileToolsDisallowedInPureCodeMode = map[string]bool{
	"read_file":                  true,
	"view_file":                  true,
	"grep_search":                true,
	"find_by_name":               true,
	"list_dir":                   true,
	"edit_file":                  true,
	"replace_file_content":       true,
	"multi_replace_file_content": true,
	"write_file":                 true,
	"write_to_file":              true,
	"sed_file":                   true,
}

// ParseAgyStreamJSON parses NDJSON lines from `agy --output-format stream-json`
// and computes exact model-billed token totals, tool call counts, and arm compliance.
func ParseAgyStreamJSON(raw []byte, arm string) (AgyStreamMetrics, error) {
	var m AgyStreamMetrics
	var stepInput, stepCache, stepOutput, stepThinking, stepTotal int
	var decoder agyStreamDecoder

	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	parsedAny := false

	for scanner.Scan() {
		env, step, ok := decoder.decodeLine(scanner.Bytes())
		if !ok {
			continue
		}
		parsedAny = true
		if env.ConversationID != "" && m.ConversationID == "" {
			m.ConversationID = env.ConversationID
		}
		if env.Init != nil && env.Init.Model != "" {
			m.ReportedModel = env.Init.Model
		}
		if su := env.StepUpdate; su != nil && su.ConversationID != "" && m.ConversationID == "" {
			m.ConversationID = su.ConversationID
		}
		if step.AgentResponseDone {
			m.LLMSteps++
			if step.Usage != nil {
				stepInput += step.Usage.InputTokens
				stepCache += step.Usage.CacheReadTokens
				stepOutput += step.Usage.OutputTokens
				stepThinking += step.Usage.ThinkingTokens
				stepTotal += step.Usage.TotalTokens
			}
		}
		if step.ToolDone {
			m.ToolCalls++
			if step.IsMCP {
				label := "mcp:" + step.MCPServerName + "/" + step.MCPToolName
				m.ToolNames = append(m.ToolNames, label)
				if step.MCPServerName == "code-mode" || step.MCPToolName == "code_read" || step.MCPToolName == "code_exec" || step.MCPToolName == "code_api" {
					m.CodeModeToolCalls++
					if arm == "native" {
						m.ArmViolations = append(m.ArmViolations, fmt.Sprintf("step %d called %s in native arm", step.StepIndex, label))
					}
				} else {
					m.OtherMCPToolCalls++
					if arm == "native" {
						m.ArmViolations = append(m.ArmViolations, fmt.Sprintf("step %d called %s in native arm", step.StepIndex, label))
					}
				}
			} else {
				m.NativeToolCalls++
				m.ToolNames = append(m.ToolNames, step.ToolName)
				if arm == "codemode" && nativeFileToolsDisallowedInPureCodeMode[step.ToolName] {
					m.ArmViolations = append(m.ArmViolations, fmt.Sprintf("step %d called native tool %s in codemode arm", step.StepIndex, step.ToolName))
				}
			}
		}
		if res := env.Result; res != nil {
			if res.ConversationID != "" {
				m.ConversationID = res.ConversationID
			}
			m.Status = res.Status
			m.Response = res.Response
			m.DurationSeconds = res.DurationSeconds
			m.NumTurns = res.NumTurns
			if res.Usage != nil {
				m.InputTokens = res.Usage.InputTokens
				m.CacheReadTokens = res.Usage.CacheReadTokens
				m.OutputTokens = res.Usage.OutputTokens
				m.ThinkingTokens = res.Usage.ThinkingTokens
				m.TotalBilledTokens = res.Usage.TotalTokens
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return m, err
	}
	if !parsedAny {
		return m, fmt.Errorf("no valid agy stream-json events found")
	}

	// Fall back to summed step usages if final result event was absent.
	if m.InputTokens == 0 && m.OutputTokens == 0 && (stepInput > 0 || stepOutput > 0) {
		m.InputTokens = stepInput
		m.CacheReadTokens = stepCache
		m.OutputTokens = stepOutput
		m.ThinkingTokens = stepThinking
		m.TotalBilledTokens = stepTotal
	}
	m.TotalPromptTokens = m.InputTokens + m.CacheReadTokens
	if m.TotalBilledTokens == 0 {
		m.TotalBilledTokens = m.InputTokens + m.OutputTokens
	}
	return m, nil
}

// RunWorktreeAB runs an automated apples-to-apples A/B benchmark across cfg.Arms,
// checking out a fresh detached git worktree at the same resolved commit SHA for
// every arm, invoking `agy` non-interactively with exact model & effort settings,
// grading each run inside its worktree, and cleaning up every worktree afterwards.
func RunWorktreeAB(ctx context.Context, cfg WorktreeBenchConfig) ([]WorktreeRunResult, error) {
	if strings.TrimSpace(cfg.RepoPath) == "" {
		return nil, fmt.Errorf("RepoPath is required")
	}
	if strings.TrimSpace(cfg.Prompt) == "" {
		return nil, fmt.Errorf("Prompt is required")
	}
	if len(cfg.Arms) == 0 {
		cfg.Arms = []string{"native", "hybrid"}
	}
	for _, arm := range cfg.Arms {
		if arm != "native" && arm != "hybrid" && arm != "codemode" {
			return nil, fmt.Errorf("invalid arm %q (must be native, hybrid, or codemode)", arm)
		}
	}
	if strings.TrimSpace(cfg.TaskID) == "" {
		cfg.TaskID = "worktree-task"
	}
	if strings.TrimSpace(cfg.GitRef) == "" {
		cfg.GitRef = "HEAD"
	}
	if strings.TrimSpace(cfg.AgyBin) == "" {
		cfg.AgyBin = "agy"
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Minute
	}

	// Pin the commit SHA once before arm 1 starts so every arm gets byte-for-byte
	// identical repository state even if HEAD moves mid-suite.
	probeWT, err := CreateTempWorktree(cfg.RepoPath, cfg.GitRef)
	if err != nil {
		return nil, err
	}
	pinnedSHA := probeWT.GitSHA
	repoRoot := probeWT.RepoRoot
	probeWT.Cleanup()

	results := make([]WorktreeRunResult, 0, len(cfg.Arms))
	for i, arm := range cfg.Arms {
		if cfg.Progress != nil {
			fmt.Fprintf(cfg.Progress, "[%d/%d] starting arm=%s model=%s effort=%s sha=%s\n",
				i+1, len(cfg.Arms), arm, cfg.Model, cfg.Effort, pinnedSHA[:min(10, len(pinnedSHA))])
		}
		res := runSingleWorktreeArm(ctx, cfg, repoRoot, pinnedSHA, arm, i+1)
		if cfg.Progress != nil {
			status := "FAIL"
			if res.Grade.Passed {
				status = "PASS"
			}
			fmt.Fprintf(cfg.Progress, "[%d/%d] finished arm=%s %s (score=%.2f compliant=%v) steps=%d calls=%d uncached_in=%d cache_read=%d out=%d think=%d billed=%d time=%.1fs\n",
				i+1, len(cfg.Arms), arm, status, res.Grade.Score, res.ArmCompliant,
				res.Metrics.LLMSteps, res.Metrics.ToolCalls,
				res.Metrics.InputTokens, res.Metrics.CacheReadTokens,
				res.Metrics.OutputTokens, res.Metrics.ThinkingTokens,
				res.Metrics.TotalBilledTokens, float64(res.DurationMs)/1000.0)
		}
		results = append(results, res)
	}
	return results, nil
}

func runSingleWorktreeArm(ctx context.Context, cfg WorktreeBenchConfig, repoRoot, pinnedSHA, arm string, seq int) WorktreeRunResult {
	started := time.Now()
	rec := WorktreeRunResult{
		RunID:     fmt.Sprintf("wt-%d-%s-%s", seq, cfg.TaskID, arm),
		Label:     cfg.Label,
		RepoPath:  repoRoot,
		GitSHA:    pinnedSHA,
		TaskID:    cfg.TaskID,
		TaskTitle: cfg.TaskTitle,
		Arm:       arm,
		Model:     cfg.Model,
		Effort:    cfg.Effort,
		StartedAt: started.UTC().Format(time.RFC3339),
	}

	wt, err := CreateTempWorktree(repoRoot, pinnedSHA)
	if err != nil {
		rec.Error = err.Error()
		rec.CompletedAt = time.Now().UTC().Format(time.RFC3339)
		rec.DurationMs = time.Since(started).Milliseconds()
		return rec
	}
	defer wt.Cleanup()

	args := []string{
		"--dangerously-skip-permissions",
		"--output-format", "stream-json",
		"--disable-slash-commands",
	}
	if strings.TrimSpace(cfg.Model) != "" {
		args = append(args, "--model", strings.TrimSpace(cfg.Model))
	}
	if strings.TrimSpace(cfg.Effort) != "" {
		args = append(args, "--effort", strings.TrimSpace(cfg.Effort))
	}
	args = append(args, cfg.ExtraAgyArgs...)

	runCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, cfg.AgyBin, args...)
	cmd.Dir = wt.WorktreeDir
	cmd.Stdin = strings.NewReader(WorktreeArmPrompt(arm, wt.WorktreeDir, cfg.Prompt))
	var stdout, stderr bytes.Buffer
	if cfg.Progress != nil {
		cmd.Stdout = &streamProgressTee{
			dst:      &stdout,
			progress: cfg.Progress,
			prefix:   fmt.Sprintf("[%d/%d] arm=%s", seq, max(len(cfg.Arms), 1), arm),
			started:  started,
		}
	} else {
		cmd.Stdout = &stdout
	}
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	metrics, parseErr := ParseAgyStreamJSON(stdout.Bytes(), arm)
	rec.Metrics = metrics
	rec.ArmCompliant = len(metrics.ArmViolations) == 0
	if metrics.ReportedModel != "" {
		rec.Model = metrics.ReportedModel
	}
	rec.FinalAnswerPreview = trimForGrade(metrics.Response, 220)

	if runErr != nil {
		errDetail := strings.TrimSpace(stderr.String())
		if errDetail != "" {
			rec.Error = fmt.Sprintf("%v: %s", runErr, trimForGrade(errDetail, 300))
		} else {
			rec.Error = runErr.Error()
		}
	} else if parseErr != nil {
		rec.Error = parseErr.Error()
	}

	rec.DiffStat, _ = wt.DiffStat()
	rec.StatusShort, _ = wt.StatusShort()
	rec.Grade = GradeWorktreeTask(wt.WorktreeDir, cfg.VerifyCmd, cfg.ExpectSubstrings, metrics.Response)
	if patchDir := strings.TrimSpace(cfg.PatchDir); patchDir != "" {
		if mkErr := os.MkdirAll(patchDir, 0o755); mkErr == nil {
			if patch, pErr := wt.FullPatch(); pErr == nil {
				patchPath := filepath.Join(patchDir, rec.RunID+".patch")
				if os.WriteFile(patchPath, []byte(patch), 0o644) == nil {
					rec.PatchFile = patchPath
				}
			}
			respPath := filepath.Join(patchDir, rec.RunID+".response.md")
			if os.WriteFile(respPath, []byte(metrics.Response), 0o644) == nil {
				rec.ResponseFile = respPath
			}
		}
	}
	rec.CompletedAt = time.Now().UTC().Format(time.RFC3339)
	rec.DurationMs = time.Since(started).Milliseconds()
	return rec
}

// FormatWorktreeABMarkdown renders an apples-to-apples Markdown A/B comparison
// report for git-worktree benchmark runs with exact model-billed token counts.
func FormatWorktreeABMarkdown(results []WorktreeRunResult) string {
	var b strings.Builder
	b.WriteString("# code-mode-mcp Git Worktree Live A/B Benchmark Report\n\n")
	if len(results) == 0 {
		b.WriteString("_No worktree benchmark runs recorded._\n")
		return b.String()
	}

	first := results[0]
	shaShort := first.GitSHA
	if len(shaShort) > 10 {
		shaShort = shaShort[:10]
	}
	fmt.Fprintf(&b, "- **Repository:** `%s` (`%s`)\n", first.RepoPath, shaShort)
	fmt.Fprintf(&b, "- **Task:** `%s`", first.TaskID)
	if first.TaskTitle != "" {
		fmt.Fprintf(&b, " — %s", first.TaskTitle)
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "- **Model:** `%s` | **Reasoning Effort:** `%s`\n\n", first.Model, first.Effort)

	b.WriteString("## Arm Comparison (Exact Model-Billed Tokens)\n\n")
	b.WriteString("| Arm | Pass | Compliant | LLM Steps | Calls (Nat/CM) | Uncached In | Cache Read (Hit%) | Total Prompt | Output (Think/Resp) | Billed (1:0:1) | Weighted (1:0.1:1) | Weighted (1:0.25:1) | Time |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")

	byArm := map[string]WorktreeRunResult{}
	for _, r := range results {
		byArm[r.Arm] = r
		pass := "FAIL"
		if r.Grade.Passed {
			pass = "PASS"
		}
		comp := "YES"
		if !r.ArmCompliant {
			comp = fmt.Sprintf("NO (%d)", len(r.Metrics.ArmViolations))
		}
		hitPct := 0.0
		if r.Metrics.TotalPromptTokens > 0 {
			hitPct = 100.0 * float64(r.Metrics.CacheReadTokens) / float64(r.Metrics.TotalPromptTokens)
		}
		respOut := max(r.Metrics.OutputTokens-r.Metrics.ThinkingTokens, 0)
		w01 := float64(r.Metrics.InputTokens) + 0.1*float64(r.Metrics.CacheReadTokens) + float64(r.Metrics.OutputTokens)
		w025 := float64(r.Metrics.InputTokens) + 0.25*float64(r.Metrics.CacheReadTokens) + float64(r.Metrics.OutputTokens)
		fmt.Fprintf(&b, "| %s | %s (%.2f) | %s | %d | %d (%d/%d) | %d | %d (%.1f%%) | %d | %d (%d/%d) | %d | %.0f | %.0f | %.1fs |\n",
			r.Arm, pass, r.Grade.Score, comp,
			r.Metrics.LLMSteps,
			r.Metrics.ToolCalls, r.Metrics.NativeToolCalls, r.Metrics.CodeModeToolCalls,
			r.Metrics.InputTokens, r.Metrics.CacheReadTokens, hitPct, r.Metrics.TotalPromptTokens,
			r.Metrics.OutputTokens, r.Metrics.ThinkingTokens, respOut, r.Metrics.TotalBilledTokens,
			w01, w025,
			float64(r.DurationMs)/1000.0,
		)
	}

	fmtDelta := func(base, other float64) string {
		if base <= 0 {
			return "n/a"
		}
		d := 100.0 * (other - base) / base
		if d < 0 {
			return fmt.Sprintf("**%.1f%%** (saved)", d)
		}
		return fmt.Sprintf("**+%.1f%%** (more)", d)
	}

	if nat, ok := byArm["native"]; ok {
		b.WriteString("\n## Delta vs. Native Baseline (`−` = saved, `+` = more)\n")
		natW01 := float64(nat.Metrics.InputTokens) + 0.1*float64(nat.Metrics.CacheReadTokens) + float64(nat.Metrics.OutputTokens)
		natW025 := float64(nat.Metrics.InputTokens) + 0.25*float64(nat.Metrics.CacheReadTokens) + float64(nat.Metrics.OutputTokens)
		for _, other := range []string{"hybrid", "codemode"} {
			if oth, ok2 := byArm[other]; ok2 {
				othW01 := float64(oth.Metrics.InputTokens) + 0.1*float64(oth.Metrics.CacheReadTokens) + float64(oth.Metrics.OutputTokens)
				othW025 := float64(oth.Metrics.InputTokens) + 0.25*float64(oth.Metrics.CacheReadTokens) + float64(oth.Metrics.OutputTokens)
				fmt.Fprintf(&b, "\n- **%s vs. native:**\n", other)
				fmt.Fprintf(&b, "  - Total Prompt Tokens (Input+Cache): %s (`%d -> %d`)\n",
					fmtDelta(float64(nat.Metrics.TotalPromptTokens), float64(oth.Metrics.TotalPromptTokens)),
					nat.Metrics.TotalPromptTokens, oth.Metrics.TotalPromptTokens)
				fmt.Fprintf(&b, "  - Uncached Input Tokens: %s (`%d -> %d`)\n",
					fmtDelta(float64(nat.Metrics.InputTokens), float64(oth.Metrics.InputTokens)),
					nat.Metrics.InputTokens, oth.Metrics.InputTokens)
				fmt.Fprintf(&b, "  - Cache Read Tokens: %s (`%d -> %d`)\n",
					fmtDelta(float64(nat.Metrics.CacheReadTokens), float64(oth.Metrics.CacheReadTokens)),
					nat.Metrics.CacheReadTokens, oth.Metrics.CacheReadTokens)
				fmt.Fprintf(&b, "  - Output Tokens (incl. thinking): %s (`%d -> %d`)\n",
					fmtDelta(float64(nat.Metrics.OutputTokens), float64(oth.Metrics.OutputTokens)),
					nat.Metrics.OutputTokens, oth.Metrics.OutputTokens)
				fmt.Fprintf(&b, "  - Thinking Tokens: %s (`%d -> %d`)\n",
					fmtDelta(float64(nat.Metrics.ThinkingTokens), float64(oth.Metrics.ThinkingTokens)),
					nat.Metrics.ThinkingTokens, oth.Metrics.ThinkingTokens)
				fmt.Fprintf(&b, "  - Billed Total (1:0:1, Uncached In + Out): %s (`%d -> %d`)\n",
					fmtDelta(float64(nat.Metrics.TotalBilledTokens), float64(oth.Metrics.TotalBilledTokens)),
					nat.Metrics.TotalBilledTokens, oth.Metrics.TotalBilledTokens)
				fmt.Fprintf(&b, "  - Weighted Cost (1:0.1:1): %s (`%.0f -> %.0f`)\n",
					fmtDelta(natW01, othW01), natW01, othW01)
				fmt.Fprintf(&b, "  - Weighted Cost (1:0.25:1): %s (`%.0f -> %.0f`)\n",
					fmtDelta(natW025, othW025), natW025, othW025)
				fmt.Fprintf(&b, "  - LLM Steps / Tool Calls: **`%d -> %d` steps** | **`%d -> %d` calls** | **Time: `%.1fs -> %.1fs`**\n",
					nat.Metrics.LLMSteps, oth.Metrics.LLMSteps,
					nat.Metrics.ToolCalls, oth.Metrics.ToolCalls,
					float64(nat.DurationMs)/1000.0, float64(oth.DurationMs)/1000.0)
			}
		}
	}

	b.WriteString("\n## Run Details & Verification\n")
	for _, r := range results {
		fmt.Fprintf(&b, "\n### Arm: `%s` (`%s`)\n", r.Arm, r.RunID)
		if r.Metrics.ConversationID != "" {
			fmt.Fprintf(&b, "- **Conversation ID:** `%s`\n", r.Metrics.ConversationID)
		}
		fmt.Fprintf(&b, "- **Grade:** %v (score=%.2f) — %s\n", r.Grade.Passed, r.Grade.Score, r.Grade.Details)
		if r.Error != "" {
			fmt.Fprintf(&b, "- **Runner Error:** %s\n", r.Error)
		}
		if len(r.Metrics.ArmViolations) > 0 {
			fmt.Fprintf(&b, "- **Arm Violations:** %s\n", strings.Join(r.Metrics.ArmViolations, "; "))
		}
		if len(r.Metrics.ToolNames) > 0 {
			fmt.Fprintf(&b, "- **Tool Sequence:** `%s`\n", strings.Join(r.Metrics.ToolNames, " -> "))
		}
		if r.DiffStat != "" {
			fmt.Fprintf(&b, "- **Diff Stat:**\n```text\n%s\n```\n", r.DiffStat)
		}
	}

	return b.String()
}

type streamProgressTee struct {
	dst      *bytes.Buffer
	progress io.Writer
	prefix   string
	started  time.Time
	partial  []byte
	steps    int
	decoder  agyStreamDecoder
}

func (w *streamProgressTee) Write(p []byte) (int, error) {
	_, _ = w.dst.Write(p)
	w.partial = append(w.partial, p...)
	for {
		idx := bytes.IndexByte(w.partial, '\n')
		if idx < 0 {
			break
		}
		line := bytes.TrimSpace(w.partial[:idx])
		w.partial = w.partial[idx+1:]
		w.emitLine(line)
	}
	return len(p), nil
}

func (w *streamProgressTee) emitLine(line []byte) {
	if w.progress == nil {
		return
	}
	_, step, ok := w.decoder.decodeLine(line)
	if !ok {
		return
	}
	elapsed := time.Since(w.started).Seconds()
	if step.AgentResponseDone {
		w.steps++
		fmt.Fprintf(w.progress, "%s step=%d done (%.1fs)\n", w.prefix, w.steps, elapsed)
	}
	if step.ToolDone {
		name := step.ToolName
		if step.IsMCP && step.MCPToolName != "" {
			name = "mcp:" + step.MCPToolName
		}
		fmt.Fprintf(w.progress, "%s tool=%s (%.1fs)\n", w.prefix, name, elapsed)
	}
}
