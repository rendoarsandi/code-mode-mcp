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
	VerifyTimeout    time.Duration
	ExtraAgyArgs     []string
	PatchDir         string    // Optional directory to save each arm's unified patch & final response
	Progress         io.Writer // Optional writer for live per-arm progress lines (e.g. os.Stderr)
}

const defaultWorktreeVerifyTimeout = 3 * time.Minute

// AgyStepUsage captures per-step token counts and cache-eviction/compaction flags
// for a single completed agent_response step.
type AgyStepUsage struct {
	StepIndex       int     `json:"stepIndex"`
	DurationSeconds float64 `json:"durationSeconds,omitempty"`
	InputTokens     int     `json:"inputTokens"`
	CacheReadTokens int     `json:"cacheReadTokens"`
	OutputTokens    int     `json:"outputTokens"`
	ThinkingTokens  int     `json:"thinkingTokens"`
	TotalTokens     int     `json:"totalTokens"`
	CacheEviction   bool    `json:"cacheEviction,omitempty"`
	EvictionReason  string  `json:"evictionReason,omitempty"`
}

// AgyStreamMetrics captures exact model-billed token usage and tool-call telemetry
// parsed from `agy --output-format stream-json` NDJSON output.
type AgyStreamMetrics struct {
	ConversationID    string   `json:"conversationId,omitempty"`
	ReportedModel     string   `json:"reportedModel,omitempty"`
	Status            string   `json:"status"`
	Response          string   `json:"-"`
	DurationSeconds             float64  `json:"durationSeconds"`
	AgentDurationSeconds        float64  `json:"agentDurationSeconds,omitempty"`
	ToolDurationSeconds         float64  `json:"toolDurationSeconds,omitempty"`
	CodeModeToolDurationSeconds float64  `json:"codeModeToolDurationSeconds,omitempty"`
	NativeToolDurationSeconds   float64  `json:"nativeToolDurationSeconds,omitempty"`
	NumTurns                    int      `json:"numTurns"`
	LLMSteps          int      `json:"llmSteps"`
	InputTokens       int      `json:"inputTokens"`
	CacheReadTokens   int      `json:"cacheReadTokens"`
	TotalPromptTokens int      `json:"totalPromptTokens"`
	OutputTokens      int      `json:"outputTokens"`
	ThinkingTokens    int      `json:"thinkingTokens"`
	TotalBilledTokens int      `json:"totalBilledTokens"`
	ToolCalls          int            `json:"toolCalls"`
	ToolErrors         int            `json:"toolErrors,omitempty"`
	NativeToolCalls    int            `json:"nativeToolCalls"`
	CodeModeToolCalls int      `json:"codeModeToolCalls"`
	OtherMCPToolCalls int      `json:"otherMcpToolCalls"`
	ToolNames          []string       `json:"toolNames,omitempty"`
	ArmViolations      []string       `json:"armViolations,omitempty"`
	StepUsages         []AgyStepUsage `json:"stepUsages,omitempty"`
	CacheEvictionCount int            `json:"cacheEvictionCount,omitempty"`
	CacheEvictionSteps []int          `json:"cacheEvictionSteps,omitempty"`
}

// WorktreeRunResult records one arm's complete apples-to-apples worktree run.
type WorktreeRunResult struct {
	RunID              string           `json:"runId"`
	Label              string           `json:"label,omitempty"`
	Repeat             int              `json:"repeat,omitempty"`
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
	AgyWallMs          int64            `json:"agyWallMs,omitempty"`
	HarnessMs          int64            `json:"harnessMs,omitempty"`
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
	case "codemode":
		policy = fmt.Sprintf(`BENCHMARK ARM: CODE MODE
STRICT RULES:
- Call MCP server "code-mode" directly via call_mcp_tool (do NOT read_file schema JSONs):
  code_read({code?, vars?, cwd?, sessionId?, resetSession?, maxOutputBytes?, timeoutMs?, outputId?, outputOffset?})
  code_exec({code?, vars?, files?, edits?, cwd?, sessionId?, resetSession?, dryRun?, atomic?, diffMode?, allowShell?, maxOutputBytes?, timeoutMs?, outputId?, outputOffset?})
  Pass cwd: %q on every call (or on first call while reusing sessionId: "bench" for sticky cwd/warm VM). Goja ES6 — fs.*, no await/import. Do NOT use native file read/search/edit tools.
- Reads (<=9600B/call; return objects, never JSON.stringify null,2): never call fs.read blindly on a single >8KB file—use fs.symbols/fs.readFn/fs.readLines/fs.readSmart; use fs.readMany only for <=8KB; for 2+ <=8KB files (>8KB combined), issue parallel code_read calls (1 file/call) in the SAME turn. APIs: fs.glob(pat?, opts?), fs.list(dir?, opts?), fs.exists(path), fs.callers(sym, glob?, opts?) (->[{file,caller,receiver?,startLine,endLine,hitLines,snippets,text?}]), fs.findSymbol(sym, glob?, opts?), fs.grepFn(re, glob?, opts?), fs.grepMany(pats, globOrDir?, opts?) ({ignore,ignoreCase:true,flags}), fs.symbols(path), fs.readFn(path, symOrArr, maxLines?), fs.readFnAt(path, line, maxLines?), fs.readLines(path, start?, end?), fs.readSmart(pathOrArr, opts?), fs.read(path, start?, end?).
- Whole-word renames: skip discovery code_read; run grep + fs.replaceAll + sh.check in ONE code_exec (diffMode:'stat') returning ONLY compact counts (not the file array): var f=[...new Set(fs.grep("\\bOld\\b",".",{maxHits:1000}).map(h=>h.file))]; var r=fs.replaceAll(f,"Old","New",{wholeWord:true}); var t=sh.check(verifyCmd); return {n:r.filesChanged,occ:r.totalOccurrences,left:fs.grep("\\bOld\\b",".",{maxHits:20}).length,ok:t.ok,code:t.code}; Summarize counts and verification concisely without listing every changed file.
- Edits in code_exec (diffMode:'stat'): prefer flat code Arguments using fs.edit, fs.editLines, fs.append(path, content) (to append tests/code at EOF without repeating target lines), fs.replaceAll + sh.check(cmdString, optsOrRe?) together (auto-commits; non-enumerable .stdout/.stderr/.output/.out; print .ok/.code). Avoid large nested edits[]/vars blobs in Arguments unless content has raw backticks/interpolation, where files:[{path,content}] or vars + fs.write handles Go/backtick/multiline files cleanly. Do NOT follow passing code_exec with redundant run_command git status/diff or re-run passing tests unless asked.
- Work strictly inside %s; do not modify files outside %s.`, worktreeDir, worktreeDir, worktreeDir)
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
	ToolError         bool
	StepIndex         int
	ToolName          string
	IsMCP             bool
	MCPServerName     string
	MCPToolName       string
	DurationSeconds   float64
	Usage             *agyUsagePayload
}

type agyStreamDecoder struct {
	seenTool    map[int]bool
	seenToolErr map[int]bool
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
			step.DurationSeconds = su.DurationSeconds
			step.Usage = su.Usage
		}
		if su.StepType == "tool" && (su.State == "DONE" || su.State == "ERROR") {
			isErr := su.State == "ERROR"
			if isErr {
				if d.seenToolErr == nil {
					d.seenToolErr = map[int]bool{}
				}
				if !d.seenToolErr[su.StepIndex] {
					d.seenToolErr[su.StepIndex] = true
					step.ToolError = true
				} else {
					return env, step, true
				}
			} else {
				if d.seenTool == nil {
					d.seenTool = map[int]bool{}
				}
				if !d.seenTool[su.StepIndex] {
					d.seenTool[su.StepIndex] = true
					step.ToolDone = true
				} else {
					return env, step, true
				}
			}
			step.DurationSeconds = su.DurationSeconds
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
	var hasPrevStep bool
	var prevCache, prevPrompt int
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
			m.AgentDurationSeconds += step.DurationSeconds
			if step.Usage != nil {
				u := step.Usage
				stepInput += u.InputTokens
				stepCache += u.CacheReadTokens
				stepOutput += u.OutputTokens
				stepThinking += u.ThinkingTokens
				stepTotal += u.TotalTokens

				su := AgyStepUsage{
					StepIndex:       step.StepIndex,
					DurationSeconds: step.DurationSeconds,
					InputTokens:     u.InputTokens,
					CacheReadTokens: u.CacheReadTokens,
					OutputTokens:    u.OutputTokens,
					ThinkingTokens:  u.ThinkingTokens,
					TotalTokens:     u.TotalTokens,
				}
				curPrompt := u.InputTokens + u.CacheReadTokens
				if hasPrevStep {
					switch {
					case prevPrompt >= 16000 && curPrompt < (prevPrompt*7)/10:
						su.CacheEviction = true
						su.EvictionReason = "prompt_shrink"
					case prevCache >= 4000 && u.CacheReadTokens < prevCache/2 && curPrompt >= (prevPrompt*8)/10 && u.InputTokens >= prevCache/2:
						su.CacheEviction = true
						su.EvictionReason = "cache_drop"
					}
				}
				if su.CacheEviction {
					m.CacheEvictionCount++
					m.CacheEvictionSteps = append(m.CacheEvictionSteps, su.StepIndex)
				}
				m.StepUsages = append(m.StepUsages, su)
				prevCache = u.CacheReadTokens
				prevPrompt = curPrompt
				hasPrevStep = true
			}
		}
		if step.ToolError {
			m.ToolErrors++
			label := step.ToolName
			if step.IsMCP {
				label = "mcp:" + step.MCPServerName + "/" + step.MCPToolName
			}
			m.ToolNames = append(m.ToolNames, label+"[ERROR]")
		}
		if step.ToolDone {
			m.ToolCalls++
			m.ToolDurationSeconds += step.DurationSeconds
			if step.IsMCP {
				label := "mcp:" + step.MCPServerName + "/" + step.MCPToolName
				m.ToolNames = append(m.ToolNames, label)
				if step.MCPServerName == "code-mode" || step.MCPToolName == "code_read" || step.MCPToolName == "code_exec" || step.MCPToolName == "code_api" {
					m.CodeModeToolCalls++
					m.CodeModeToolDurationSeconds += step.DurationSeconds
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
				m.NativeToolDurationSeconds += step.DurationSeconds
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
		cfg.Arms = []string{"native", "codemode"}
	}
	for _, arm := range cfg.Arms {
		if arm != "native" && arm != "codemode" {
			return nil, fmt.Errorf("invalid arm %q (must be native or codemode)", arm)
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
	if cfg.VerifyTimeout <= 0 {
		cfg.VerifyTimeout = defaultWorktreeVerifyTimeout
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
		res := runSingleWorktreeArm(ctx, cfg, repoRoot, pinnedSHA, arm, i+1, len(cfg.Arms))
		if cfg.Progress != nil {
			status := "FAIL"
			if res.Grade.Passed {
				status = "PASS"
			}
			evictNote := ""
			if res.Metrics.CacheEvictionCount > 0 {
				evictNote = fmt.Sprintf(" evictions=%d(%v)", res.Metrics.CacheEvictionCount, res.Metrics.CacheEvictionSteps)
			}
			fmt.Fprintf(cfg.Progress, "[%d/%d] finished arm=%s %s (score=%.2f compliant=%v) steps=%d calls=%d uncached_in=%d cache_read=%d out=%d think=%d billed=%d%s agy=%.1fs (agent=%.1fs tool=%.1fs) harness=%.1fs total=%.1fs\n",
				i+1, len(cfg.Arms), arm, status, res.Grade.Score, res.ArmCompliant,
				res.Metrics.LLMSteps, res.Metrics.ToolCalls,
				res.Metrics.InputTokens, res.Metrics.CacheReadTokens,
				res.Metrics.OutputTokens, res.Metrics.ThinkingTokens,
				res.Metrics.TotalBilledTokens, evictNote,
				float64(res.AgyWallMs)/1000.0,
				res.Metrics.AgentDurationSeconds,
				res.Metrics.ToolDurationSeconds,
				float64(res.HarnessMs)/1000.0,
				float64(res.DurationMs)/1000.0)
		}
		results = append(results, res)
	}
	return results, nil
}

func runSingleWorktreeArm(ctx context.Context, cfg WorktreeBenchConfig, repoRoot, pinnedSHA, arm string, seq, total int) WorktreeRunResult {
	started := time.Now()
	progressPrefix := fmt.Sprintf("[%d/%d] arm=%s", seq, max(total, 1), arm)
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
	defer func() {
		wt.Cleanup()
		if cfg.Progress != nil {
			fmt.Fprintf(cfg.Progress, "%s cleaned worktree %s\n", progressPrefix, wt.WorktreeDir)
		}
	}()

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
	configureBenchProcessGroup(cmd)
	cmd.Stdin = strings.NewReader(WorktreeArmPrompt(arm, wt.WorktreeDir, cfg.Prompt))
	var stdout, stderr bytes.Buffer
	if cfg.Progress != nil {
		cmd.Stdout = &streamProgressTee{
			dst:      &stdout,
			progress: cfg.Progress,
			prefix:   progressPrefix,
			started:  started,
		}
	} else {
		cmd.Stdout = &stdout
	}
	cmd.Stderr = &stderr

	agyStarted := time.Now()
	runErr := cmd.Run()
	rec.AgyWallMs = time.Since(agyStarted).Milliseconds()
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
	rec.Grade = GradeWorktreeTaskWithTimeout(wt.WorktreeDir, cfg.VerifyCmd, cfg.ExpectSubstrings, metrics.Response, cfg.VerifyTimeout)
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
	rec.HarnessMs = max(rec.DurationMs-rec.AgyWallMs, 0)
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
	b.WriteString("| Arm | Pass | Compliant | LLM Steps | Calls (Nat/CM) | Uncached In | Cache Read (Hit%) | Total Prompt | Output (Think/Resp) | Raw (1:0:1) | Billed (1:0.05:1) | Gemini 4 (1:0.05:5) | Agy Time (Agent/Tool) | Harness | Total |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")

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
		b95 := float64(r.Metrics.InputTokens) + 0.05*float64(r.Metrics.CacheReadTokens) + float64(r.Metrics.OutputTokens)
		g4 := float64(r.Metrics.InputTokens) + 0.05*float64(r.Metrics.CacheReadTokens) + 5.0*float64(r.Metrics.OutputTokens)
		agyMs := r.AgyWallMs
		if agyMs == 0 && r.Metrics.DurationSeconds > 0 {
			agyMs = int64(r.Metrics.DurationSeconds * 1000.0)
		}
		harnessMs := r.HarnessMs
		if harnessMs == 0 && r.DurationMs > agyMs {
			harnessMs = r.DurationMs - agyMs
		}
		fmt.Fprintf(&b, "| %s | %s (%.2f) | %s | %d | %d (%d/%d) | %d | %d (%.1f%%) | %d | %d (%d/%d) | %d | %.0f | %.0f | %.1fs (%.1f/%.1f) | %.1fs | %.1fs |\n",
			r.Arm, pass, r.Grade.Score, comp,
			r.Metrics.LLMSteps,
			r.Metrics.ToolCalls, r.Metrics.NativeToolCalls, r.Metrics.CodeModeToolCalls,
			r.Metrics.InputTokens, r.Metrics.CacheReadTokens, hitPct, r.Metrics.TotalPromptTokens,
			r.Metrics.OutputTokens, r.Metrics.ThinkingTokens, respOut, r.Metrics.TotalBilledTokens,
			b95, g4,
			float64(agyMs)/1000.0, r.Metrics.AgentDurationSeconds, r.Metrics.ToolDurationSeconds,
			float64(harnessMs)/1000.0,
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
		natB95 := float64(nat.Metrics.InputTokens) + 0.05*float64(nat.Metrics.CacheReadTokens) + float64(nat.Metrics.OutputTokens)
		natG4 := float64(nat.Metrics.InputTokens) + 0.05*float64(nat.Metrics.CacheReadTokens) + 5.0*float64(nat.Metrics.OutputTokens)
		for _, other := range []string{"codemode"} {
			if oth, ok2 := byArm[other]; ok2 {
				othB95 := float64(oth.Metrics.InputTokens) + 0.05*float64(oth.Metrics.CacheReadTokens) + float64(oth.Metrics.OutputTokens)
				othG4 := float64(oth.Metrics.InputTokens) + 0.05*float64(oth.Metrics.CacheReadTokens) + 5.0*float64(oth.Metrics.OutputTokens)
				natAgy := float64(nat.AgyWallMs) / 1000.0
				if natAgy == 0 {
					natAgy = nat.Metrics.DurationSeconds
				}
				othAgy := float64(oth.AgyWallMs) / 1000.0
				if othAgy == 0 {
					othAgy = oth.Metrics.DurationSeconds
				}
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
				fmt.Fprintf(&b, "  - Raw Total (1:0:1, Uncached In + Out): %s (`%d -> %d`)\n",
					fmtDelta(float64(nat.Metrics.TotalBilledTokens), float64(oth.Metrics.TotalBilledTokens)),
					nat.Metrics.TotalBilledTokens, oth.Metrics.TotalBilledTokens)
				fmt.Fprintf(&b, "  - Billed Total (1:0.05:1, 95%% cache discount): %s (`%.0f -> %.0f`)\n",
					fmtDelta(natB95, othB95), natB95, othB95)
				fmt.Fprintf(&b, "  - Gemini 4 Cost Ratio (1:0.05:5, 95%% cache discount + 5x out): %s (`%.0f -> %.0f`)\n",
					fmtDelta(natG4, othG4), natG4, othG4)
				fmt.Fprintf(&b, "  - LLM Steps / Tool Calls: **`%d -> %d` steps** | **`%d -> %d` calls**\n",
					nat.Metrics.LLMSteps, oth.Metrics.LLMSteps,
					nat.Metrics.ToolCalls, oth.Metrics.ToolCalls)
				fmt.Fprintf(&b, "  - Agy Wall Time: %s (`%.1fs -> %.1fs`) | Agent: %s (`%.1fs -> %.1fs`) | Tool: %s (`%.1fs -> %.1fs`) | Total (incl. harness): `%.1fs -> %.1fs`\n",
					fmtDelta(natAgy, othAgy), natAgy, othAgy,
					fmtDelta(nat.Metrics.AgentDurationSeconds, oth.Metrics.AgentDurationSeconds), nat.Metrics.AgentDurationSeconds, oth.Metrics.AgentDurationSeconds,
					fmtDelta(nat.Metrics.ToolDurationSeconds, oth.Metrics.ToolDurationSeconds), nat.Metrics.ToolDurationSeconds, oth.Metrics.ToolDurationSeconds,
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
		if r.Metrics.ToolErrors > 0 {
			fmt.Fprintf(&b, "- **Tool Errors:** %d\n", r.Metrics.ToolErrors)
		}
		if r.Metrics.CacheEvictionCount > 0 {
			var reasons []string
			for _, su := range r.Metrics.StepUsages {
				if su.CacheEviction {
					reasons = append(reasons, fmt.Sprintf("step %d (%s: in=%d, cache=%d)", su.StepIndex, su.EvictionReason, su.InputTokens, su.CacheReadTokens))
				}
			}
			fmt.Fprintf(&b, "- **Cache Evictions / Compaction:** %d (%s)\n", r.Metrics.CacheEvictionCount, strings.Join(reasons, "; "))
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
		if step.DurationSeconds > 0 {
			fmt.Fprintf(w.progress, "%s step=%d done (dur=%.1fs, elapsed=%.1fs)\n", w.prefix, w.steps, step.DurationSeconds, elapsed)
		} else {
			fmt.Fprintf(w.progress, "%s step=%d done (%.1fs)\n", w.prefix, w.steps, elapsed)
		}
	}
	if step.ToolError {
		name := step.ToolName
		if step.IsMCP && step.MCPToolName != "" {
			name = "mcp:" + step.MCPToolName
		}
		fmt.Fprintf(w.progress, "%s tool-error=%s (elapsed=%.1fs)\n", w.prefix, name, elapsed)
	}
	if step.ToolDone {
		name := step.ToolName
		if step.IsMCP && step.MCPToolName != "" {
			name = "mcp:" + step.MCPToolName
		}
		if step.DurationSeconds > 0 {
			fmt.Fprintf(w.progress, "%s tool=%s (dur=%.1fs, elapsed=%.1fs)\n", w.prefix, name, step.DurationSeconds, elapsed)
		} else {
			fmt.Fprintf(w.progress, "%s tool=%s (%.1fs)\n", w.prefix, name, elapsed)
		}
	}
}
