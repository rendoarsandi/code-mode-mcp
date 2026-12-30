package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// WorktreeSuiteConfig defines a multi-task, optionally repeated live A/B
// benchmark suite executed on isolated detached git worktrees pinned to one SHA.
type WorktreeSuiteConfig struct {
	RepoPath      string              `json:"repoPath"`
	GitRef        string              `json:"gitRef,omitempty"`
	Model         string              `json:"model,omitempty"`
	Effort        string              `json:"effort,omitempty"`
	Arms          []string            `json:"arms,omitempty"`
	Label         string              `json:"label,omitempty"`
	AgyBin        string              `json:"agyBin,omitempty"`
	Timeout       string              `json:"timeout,omitempty"`       // Go duration (e.g. "20m")
	VerifyTimeout string              `json:"verifyTimeout,omitempty"` // Go duration (e.g. "5m")
	Repeats       int                 `json:"repeats,omitempty"`       // Default 1
	PatchDir      string              `json:"patchDir,omitempty"`
	Tasks         []WorktreeSuiteTask `json:"tasks"`
}

// WorktreeSuiteTask defines one task inside a WorktreeSuiteConfig.
type WorktreeSuiteTask struct {
	ID               string   `json:"id"`
	Title            string   `json:"title,omitempty"`
	Prompt           string   `json:"prompt,omitempty"`
	PromptFile       string   `json:"promptFile,omitempty"`
	VerifyCmd        string   `json:"verifyCmd,omitempty"`
	ExpectSubstrings []string `json:"expectSubstrings,omitempty"`
	Timeout          string   `json:"timeout,omitempty"`
	VerifyTimeout    string   `json:"verifyTimeout,omitempty"`
	Repeats          int      `json:"repeats,omitempty"`
}

// WorktreeSuiteOptions overrides suite defaults at runtime (for example via CLI flags).
type WorktreeSuiteOptions struct {
	RepoPath      string
	GitRef        string
	Model         string
	Effort        string
	Arms          []string
	Label         string
	AgyBin        string
	Timeout       time.Duration
	VerifyTimeout time.Duration
	Repeats       int
	PatchDir      string
	Progress      io.Writer
}

// ResolvedSuiteTask holds a validated, ready-to-run suite task.
type ResolvedSuiteTask struct {
	ID               string
	Title            string
	Prompt           string
	VerifyCmd        string
	ExpectSubstrings []string
	Timeout          time.Duration
	VerifyTimeout    time.Duration
	Repeats          int
}

// WorktreeArmAggregate aggregates exact metrics across runs for one arm.
type WorktreeArmAggregate struct {
	Arm                 string  `json:"arm"`
	Runs                int     `json:"runs"`
	Passed              int     `json:"passed"`
	Compliant           int     `json:"compliant"`
	CacheEvictionRuns   int     `json:"cacheEvictionRuns"`
	CacheEvictionEvents int     `json:"cacheEvictionEvents"`
	ToolErrors          int     `json:"toolErrors,omitempty"`
	LLMSteps            int     `json:"llmSteps"`
	ToolCalls           int     `json:"toolCalls"`
	NativeToolCalls     int     `json:"nativeToolCalls"`
	CodeModeToolCalls   int     `json:"codeModeToolCalls"`
	InputTokens         int     `json:"inputTokens"`
	CacheReadTokens     int     `json:"cacheReadTokens"`
	TotalPromptTokens   int     `json:"totalPromptTokens"`
	OutputTokens        int     `json:"outputTokens"`
	ThinkingTokens      int     `json:"thinkingTokens"`
	RawTokens           int     `json:"rawTokens"`
	Billed95Tokens      float64 `json:"billed95Tokens"`
	Gemini4Tokens       float64 `json:"gemini4Tokens"`
	DurationSeconds     float64 `json:"durationSeconds"`
	AgySeconds          float64 `json:"agySeconds"`
	AgentSeconds        float64 `json:"agentSeconds"`
	ToolSeconds         float64 `json:"toolSeconds"`
}

// WorktreeMetricStats captures mean, median, min, and max across repeat bundles.
type WorktreeMetricStats struct {
	Mean   float64 `json:"mean"`
	Median float64 `json:"median"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
}

// WorktreeSuiteArmSummary summarizes an arm across the suite and per-repeat bundles.
type WorktreeSuiteArmSummary struct {
	Totals              WorktreeArmAggregate `json:"totals"`
	TotalPromptPerRun   WorktreeMetricStats  `json:"totalPromptPerRun,omitempty"`
	UncachedInPerRun    WorktreeMetricStats  `json:"uncachedInPerRun,omitempty"`
	RawPerRun           WorktreeMetricStats  `json:"rawPerRun,omitempty"`
	Billed95PerRun      WorktreeMetricStats  `json:"billed95PerRun,omitempty"`
	Gemini4PerRun       WorktreeMetricStats  `json:"gemini4PerRun,omitempty"`
	DurationPerRun      WorktreeMetricStats  `json:"durationPerRun,omitempty"`
	TotalPromptPerSuite WorktreeMetricStats  `json:"totalPromptPerSuite,omitempty"`
	RawPerSuite         WorktreeMetricStats  `json:"rawPerSuite,omitempty"`
	Billed95PerSuite    WorktreeMetricStats  `json:"billed95PerSuite,omitempty"`
	Gemini4PerSuite     WorktreeMetricStats  `json:"gemini4PerSuite,omitempty"`
	DurationPerSuite    WorktreeMetricStats  `json:"durationPerSuite,omitempty"`
}

// WorktreeTaskSummary summarizes one task's results across repeats per arm.
type WorktreeTaskSummary struct {
	TaskID    string                          `json:"taskId"`
	TaskTitle string                          `json:"taskTitle,omitempty"`
	ByArm     map[string]WorktreeArmAggregate `json:"byArm"`
}

// WorktreeSuiteReport holds all run records and computed aggregates for a suite.
type WorktreeSuiteReport struct {
	Label      string                             `json:"label,omitempty"`
	RepoPath   string                             `json:"repoPath"`
	GitSHA     string                             `json:"gitSha"`
	Model      string                             `json:"model"`
	Effort     string                             `json:"effort"`
	Arms       []string                           `json:"arms"`
	Repeats    int                                `json:"repeats"`
	TaskCount  int                                `json:"taskCount"`
	StartedAt  string                             `json:"startedAt"`
	FinishedAt string                             `json:"finishedAt"`
	Results    []WorktreeRunResult                `json:"results"`
	ByArm      map[string]WorktreeSuiteArmSummary `json:"byArm"`
	ByTask     []WorktreeTaskSummary              `json:"byTask"`
}

// LoadWorktreeSuiteConfig reads and parses a suite JSON file.
func LoadWorktreeSuiteConfig(path string) (WorktreeSuiteConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return WorktreeSuiteConfig{}, fmt.Errorf("read suite file %s: %w", path, err)
	}
	var cfg WorktreeSuiteConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return WorktreeSuiteConfig{}, fmt.Errorf("parse suite file %s: %w", path, err)
	}
	return cfg, nil
}

func parseOptionalDuration(field, raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid %s duration %q", field, raw)
	}
	return d, nil
}

func validateArms(arms []string) ([]string, error) {
	if len(arms) == 0 {
		return []string{"native", "codemode"}, nil
	}
	seen := make(map[string]bool, len(arms))
	out := make([]string, 0, len(arms))
	for _, arm := range arms {
		arm = strings.TrimSpace(arm)
		if arm != "native" && arm != "codemode" {
			return nil, fmt.Errorf("invalid arm %q (must be native or codemode)", arm)
		}
		if !seen[arm] {
			seen[arm] = true
			out = append(out, arm)
		}
	}
	return out, nil
}

// RunWorktreeSuite validates and runs every task and repeat in cfg against one
// pinned commit SHA, returning both raw records and aggregated statistics.
func RunWorktreeSuite(ctx context.Context, cfg WorktreeSuiteConfig, baseDir string, opts WorktreeSuiteOptions) (*WorktreeSuiteReport, error) {
	repoPath := strings.TrimSpace(cfg.RepoPath)
	if strings.TrimSpace(opts.RepoPath) != "" {
		repoPath = strings.TrimSpace(opts.RepoPath)
	}
	if repoPath == "" {
		return nil, fmt.Errorf("suite repoPath is required")
	}
	gitRef := strings.TrimSpace(cfg.GitRef)
	if strings.TrimSpace(opts.GitRef) != "" {
		gitRef = strings.TrimSpace(opts.GitRef)
	}
	if gitRef == "" {
		gitRef = "HEAD"
	}
	model := strings.TrimSpace(cfg.Model)
	if strings.TrimSpace(opts.Model) != "" {
		model = strings.TrimSpace(opts.Model)
	}
	effort := strings.TrimSpace(cfg.Effort)
	if strings.TrimSpace(opts.Effort) != "" {
		effort = strings.TrimSpace(opts.Effort)
	}
	label := strings.TrimSpace(cfg.Label)
	if strings.TrimSpace(opts.Label) != "" {
		label = strings.TrimSpace(opts.Label)
	}
	agyBin := strings.TrimSpace(cfg.AgyBin)
	if strings.TrimSpace(opts.AgyBin) != "" {
		agyBin = strings.TrimSpace(opts.AgyBin)
	}
	if agyBin == "" {
		agyBin = "agy"
	}
	patchDir := strings.TrimSpace(cfg.PatchDir)
	if strings.TrimSpace(opts.PatchDir) != "" {
		patchDir = strings.TrimSpace(opts.PatchDir)
	}
	armsIn := cfg.Arms
	if len(opts.Arms) > 0 {
		armsIn = opts.Arms
	}
	arms, err := validateArms(armsIn)
	if err != nil {
		return nil, err
	}

	defaultTimeout, err := parseOptionalDuration("timeout", cfg.Timeout)
	if err != nil {
		return nil, err
	}
	if opts.Timeout > 0 {
		defaultTimeout = opts.Timeout
	}
	if defaultTimeout <= 0 {
		defaultTimeout = 5 * time.Minute
	}

	defaultVerifyTimeout, err := parseOptionalDuration("verifyTimeout", cfg.VerifyTimeout)
	if err != nil {
		return nil, err
	}
	if opts.VerifyTimeout > 0 {
		defaultVerifyTimeout = opts.VerifyTimeout
	}
	if defaultVerifyTimeout <= 0 {
		defaultVerifyTimeout = defaultWorktreeVerifyTimeout
	}

	defaultRepeats := cfg.Repeats
	if opts.Repeats > 0 {
		defaultRepeats = opts.Repeats
	}
	if defaultRepeats <= 0 {
		defaultRepeats = 1
	}

	if len(cfg.Tasks) == 0 {
		return nil, fmt.Errorf("suite tasks must be non-empty")
	}
	seenIDs := make(map[string]bool, len(cfg.Tasks))
	resolvedTasks := make([]ResolvedSuiteTask, 0, len(cfg.Tasks))
	for i, t := range cfg.Tasks {
		id := strings.TrimSpace(t.ID)
		if id == "" {
			return nil, fmt.Errorf("suite task[%d] is missing id", i)
		}
		if seenIDs[id] {
			return nil, fmt.Errorf("duplicate suite task id %q", id)
		}
		seenIDs[id] = true

		prompt := strings.TrimSpace(t.Prompt)
		if pf := strings.TrimSpace(t.PromptFile); pf != "" {
			if !filepath.IsAbs(pf) && baseDir != "" {
				pf = filepath.Join(baseDir, pf)
			}
			raw, err := os.ReadFile(pf)
			if err != nil {
				return nil, fmt.Errorf("suite task %q promptFile: %w", id, err)
			}
			prompt = strings.TrimSpace(string(raw))
		}
		if prompt == "" {
			return nil, fmt.Errorf("suite task %q requires prompt or promptFile", id)
		}

		tTimeout, err := parseOptionalDuration("task.timeout", t.Timeout)
		if err != nil {
			return nil, fmt.Errorf("suite task %q: %w", id, err)
		}
		if tTimeout <= 0 {
			tTimeout = defaultTimeout
		}

		tVerifyTimeout, err := parseOptionalDuration("task.verifyTimeout", t.VerifyTimeout)
		if err != nil {
			return nil, fmt.Errorf("suite task %q: %w", id, err)
		}
		if tVerifyTimeout <= 0 {
			tVerifyTimeout = defaultVerifyTimeout
		}

		repeats := t.Repeats
		if opts.Repeats > 0 {
			repeats = opts.Repeats
		}
		if repeats <= 0 {
			repeats = defaultRepeats
		}

		resolvedTasks = append(resolvedTasks, ResolvedSuiteTask{
			ID:               id,
			Title:            strings.TrimSpace(t.Title),
			Prompt:           prompt,
			VerifyCmd:        strings.TrimSpace(t.VerifyCmd),
			ExpectSubstrings: t.ExpectSubstrings,
			Timeout:          tTimeout,
			VerifyTimeout:    tVerifyTimeout,
			Repeats:          repeats,
		})
	}

	probeWT, err := CreateTempWorktree(repoPath, gitRef)
	if err != nil {
		return nil, err
	}
	pinnedSHA := probeWT.GitSHA
	repoRoot := probeWT.RepoRoot
	probeWT.Cleanup()

	startedAt := time.Now().UTC().Format(time.RFC3339)
	totalRuns := 0
	for _, t := range resolvedTasks {
		totalRuns += t.Repeats * len(arms)
	}
	results := make([]WorktreeRunResult, 0, totalRuns)

	seq := 0
	for _, task := range resolvedTasks {
		for rep := 1; rep <= task.Repeats; rep++ {
			runTaskID := task.ID
			if task.Repeats > 1 {
				runTaskID = fmt.Sprintf("%s-r%d", task.ID, rep)
			}
			taskCfg := WorktreeBenchConfig{
				RepoPath:         repoRoot,
				GitRef:           pinnedSHA,
				TaskID:           runTaskID,
				TaskTitle:        task.Title,
				Prompt:           task.Prompt,
				VerifyCmd:        task.VerifyCmd,
				ExpectSubstrings: task.ExpectSubstrings,
				Arms:             arms,
				Model:            model,
				Effort:           effort,
				Label:            label,
				AgyBin:           agyBin,
				Timeout:          task.Timeout,
				VerifyTimeout:    task.VerifyTimeout,
				PatchDir:         patchDir,
				Progress:         opts.Progress,
			}
			for _, arm := range arms {
				seq++
				if opts.Progress != nil {
					fmt.Fprintf(opts.Progress, "[suite %d/%d] task=%s rep=%d/%d arm=%s model=%s effort=%s sha=%s\n",
						seq, totalRuns, task.ID, rep, task.Repeats, arm, model, effort, pinnedSHA[:min(10, len(pinnedSHA))])
				}
				res := runSingleWorktreeArm(ctx, taskCfg, repoRoot, pinnedSHA, arm, seq, totalRuns)
				res.TaskID = task.ID
				if task.Repeats > 1 {
					res.RunID = fmt.Sprintf("wt-%d-%s-r%d-%s", seq, task.ID, rep, arm)
				} else {
					res.RunID = fmt.Sprintf("wt-%d-%s-%s", seq, task.ID, arm)
				}
				res.Repeat = rep
				if opts.Progress != nil {
					status := "FAIL"
					if res.Grade.Passed {
						status = "PASS"
					}
					evictTag := ""
					if res.Metrics.CacheEvictionCount > 0 {
						evictTag = fmt.Sprintf(" evictions=%d(%v)", res.Metrics.CacheEvictionCount, res.Metrics.CacheEvictionSteps)
					}
					errTag := ""
					if res.Metrics.ToolErrors > 0 {
						errTag = fmt.Sprintf(" tool_errors=%d", res.Metrics.ToolErrors)
					}
					fmt.Fprintf(opts.Progress, "[suite %d/%d] finished task=%s rep=%d/%d arm=%s %s (score=%.2f compliant=%v) steps=%d calls=%d uncached_in=%d cache_read=%d prompt=%d out=%d billed=%d%s%s total=%.1fs\n",
						seq, totalRuns, task.ID, rep, task.Repeats, arm, status, res.Grade.Score, res.ArmCompliant,
						res.Metrics.LLMSteps, res.Metrics.ToolCalls,
						res.Metrics.InputTokens, res.Metrics.CacheReadTokens, res.Metrics.TotalPromptTokens,
						res.Metrics.OutputTokens, res.Metrics.TotalBilledTokens, evictTag, errTag,
						float64(res.DurationMs)/1000.0)
				}
				results = append(results, res)
			}
		}
	}

	finishedAt := time.Now().UTC().Format(time.RFC3339)
	return BuildWorktreeSuiteReport(label, repoRoot, pinnedSHA, model, effort, arms, defaultRepeats, resolvedTasks, results, startedAt, finishedAt), nil
}

// BuildWorktreeSuiteReport aggregates per-arm and per-task statistics from run results.
func BuildWorktreeSuiteReport(label, repoRoot, pinnedSHA, model, effort string, arms []string, repeats int, tasks []ResolvedSuiteTask, results []WorktreeRunResult, startedAt, finishedAt string) *WorktreeSuiteReport {
	report := &WorktreeSuiteReport{
		Label:      label,
		RepoPath:   repoRoot,
		GitSHA:     pinnedSHA,
		Model:      model,
		Effort:     effort,
		Arms:       arms,
		Repeats:    repeats,
		TaskCount:  len(tasks),
		StartedAt:  startedAt,
		FinishedAt: finishedAt,
		Results:    results,
		ByArm:      make(map[string]WorktreeSuiteArmSummary, len(arms)),
		ByTask:     make([]WorktreeTaskSummary, 0, len(tasks)),
	}
	if report.Model == "" && len(results) > 0 && results[0].Model != "" {
		report.Model = results[0].Model
	}

	uniformRepeats := true
	maxRepeat := 1
	for _, t := range tasks {
		if t.Repeats > maxRepeat {
			maxRepeat = t.Repeats
		}
		if t.Repeats != tasks[0].Repeats {
			uniformRepeats = false
		}
	}
	if len(tasks) > 0 {
		if uniformRepeats {
			report.Repeats = tasks[0].Repeats
		} else {
			report.Repeats = 0
		}
	}

	taskMap := make(map[string]*WorktreeTaskSummary, len(tasks))
	for _, t := range tasks {
		ts := WorktreeTaskSummary{
			TaskID:    t.ID,
			TaskTitle: t.Title,
			ByArm:     make(map[string]WorktreeArmAggregate, len(arms)),
		}
		report.ByTask = append(report.ByTask, ts)
	}
	for i := range report.ByTask {
		taskMap[report.ByTask[i].TaskID] = &report.ByTask[i]
	}

	type suiteSeries struct {
		prompt    []float64
		uncached  []float64
		raw       []float64
		b95       []float64
		g4        []float64
		dur       []float64
		repPrompt map[int]float64
		repRaw    map[int]float64
		repB95    map[int]float64
		repG4     map[int]float64
		repDur    map[int]float64
	}
	seriesByArm := make(map[string]*suiteSeries, len(arms))
	totalsByArm := make(map[string]WorktreeArmAggregate, len(arms))
	for _, arm := range arms {
		totalsByArm[arm] = WorktreeArmAggregate{Arm: arm}
		seriesByArm[arm] = &suiteSeries{
			repPrompt: map[int]float64{},
			repRaw:    map[int]float64{},
			repB95:    map[int]float64{},
			repG4:     map[int]float64{},
			repDur:    map[int]float64{},
		}
	}

	for _, r := range results {
		b95 := float64(r.Metrics.InputTokens) + 0.05*float64(r.Metrics.CacheReadTokens) + float64(r.Metrics.OutputTokens)
		g4 := float64(r.Metrics.InputTokens) + 0.05*float64(r.Metrics.CacheReadTokens) + 5.0*float64(r.Metrics.OutputTokens)
		durSec := float64(r.DurationMs) / 1000.0
		agySec := float64(r.AgyWallMs) / 1000.0
		if agySec == 0 {
			agySec = r.Metrics.DurationSeconds
		}

		addAgg := func(a *WorktreeArmAggregate) {
			a.Arm = r.Arm
			a.Runs++
			if r.Grade.Passed {
				a.Passed++
			}
			if r.ArmCompliant {
				a.Compliant++
			}
			if r.Metrics.CacheEvictionCount > 0 {
				a.CacheEvictionRuns++
				a.CacheEvictionEvents += r.Metrics.CacheEvictionCount
			}
			a.ToolErrors += r.Metrics.ToolErrors
			a.LLMSteps += r.Metrics.LLMSteps
			a.ToolCalls += r.Metrics.ToolCalls
			a.NativeToolCalls += r.Metrics.NativeToolCalls
			a.CodeModeToolCalls += r.Metrics.CodeModeToolCalls
			a.InputTokens += r.Metrics.InputTokens
			a.CacheReadTokens += r.Metrics.CacheReadTokens
			a.TotalPromptTokens += r.Metrics.TotalPromptTokens
			a.OutputTokens += r.Metrics.OutputTokens
			a.ThinkingTokens += r.Metrics.ThinkingTokens
			a.RawTokens += r.Metrics.TotalBilledTokens
			a.Billed95Tokens += b95
			a.Gemini4Tokens += g4
			a.DurationSeconds += durSec
			a.AgySeconds += agySec
			a.AgentSeconds += r.Metrics.AgentDurationSeconds
			a.ToolSeconds += r.Metrics.ToolDurationSeconds
		}

		agg := totalsByArm[r.Arm]
		addAgg(&agg)
		totalsByArm[r.Arm] = agg

		if ts, ok := taskMap[r.TaskID]; ok {
			ta := ts.ByArm[r.Arm]
			addAgg(&ta)
			ts.ByArm[r.Arm] = ta
		}

		s := seriesByArm[r.Arm]
		if s == nil {
			s = &suiteSeries{
				repPrompt: map[int]float64{},
				repRaw:    map[int]float64{},
				repB95:    map[int]float64{},
				repG4:     map[int]float64{},
				repDur:    map[int]float64{},
			}
			seriesByArm[r.Arm] = s
		}
		s.prompt = append(s.prompt, float64(r.Metrics.TotalPromptTokens))
		s.uncached = append(s.uncached, float64(r.Metrics.InputTokens))
		s.raw = append(s.raw, float64(r.Metrics.TotalBilledTokens))
		s.b95 = append(s.b95, b95)
		s.g4 = append(s.g4, g4)
		s.dur = append(s.dur, durSec)

		repIdx := r.Repeat
		if repIdx <= 0 {
			repIdx = 1
		}
		s.repPrompt[repIdx] += float64(r.Metrics.TotalPromptTokens)
		s.repRaw[repIdx] += float64(r.Metrics.TotalBilledTokens)
		s.repB95[repIdx] += b95
		s.repG4[repIdx] += g4
		s.repDur[repIdx] += durSec
	}

	mapVals := func(m map[int]float64) []float64 {
		vals := make([]float64, 0, len(m))
		for k := 1; k <= maxRepeat; k++ {
			if v, ok := m[k]; ok {
				vals = append(vals, v)
			}
		}
		return vals
	}

	for _, arm := range arms {
		s := seriesByArm[arm]
		summary := WorktreeSuiteArmSummary{
			Totals:            totalsByArm[arm],
			TotalPromptPerRun: computeMetricStats(s.prompt),
			UncachedInPerRun:  computeMetricStats(s.uncached),
			RawPerRun:         computeMetricStats(s.raw),
			Billed95PerRun:    computeMetricStats(s.b95),
			Gemini4PerRun:     computeMetricStats(s.g4),
			DurationPerRun:    computeMetricStats(s.dur),
		}
		if uniformRepeats && maxRepeat >= 1 {
			summary.TotalPromptPerSuite = computeMetricStats(mapVals(s.repPrompt))
			summary.RawPerSuite = computeMetricStats(mapVals(s.repRaw))
			summary.Billed95PerSuite = computeMetricStats(mapVals(s.repB95))
			summary.Gemini4PerSuite = computeMetricStats(mapVals(s.repG4))
			summary.DurationPerSuite = computeMetricStats(mapVals(s.repDur))
		}
		report.ByArm[arm] = summary
	}

	return report
}

func computeMetricStats(vals []float64) WorktreeMetricStats {
	if len(vals) == 0 {
		return WorktreeMetricStats{}
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	sum := 0.0
	for _, v := range cp {
		sum += v
	}
	mid := len(cp) / 2
	median := cp[mid]
	if len(cp)%2 == 0 {
		median = (cp[mid-1] + cp[mid]) / 2.0
	}
	return WorktreeMetricStats{
		Mean:   sum / float64(len(cp)),
		Median: median,
		Min:    cp[0],
		Max:    cp[len(cp)-1],
	}
}

func hasPerSuiteSpread(r *WorktreeSuiteReport) bool {
	if r == nil {
		return false
	}
	var zero WorktreeMetricStats
	for _, arm := range r.Arms {
		s, ok := r.ByArm[arm]
		if !ok {
			continue
		}
		if s.TotalPromptPerSuite != zero ||
			s.RawPerSuite != zero ||
			s.Billed95PerSuite != zero ||
			s.Gemini4PerSuite != zero ||
			s.DurationPerSuite != zero {
			return true
		}
	}
	return false
}

// FormatWorktreeSuiteMarkdown renders a suite-level Markdown report with
// cumulative totals, per-task means, repeat spreads, and cache-eviction flags.
func FormatWorktreeSuiteMarkdown(r *WorktreeSuiteReport) string {
	var b strings.Builder
	b.WriteString("# code-mode-mcp Git Worktree Suite Benchmark Report\n\n")
	if r == nil || len(r.Results) == 0 {
		b.WriteString("_No suite benchmark runs recorded._\n")
		return b.String()
	}

	shaShort := r.GitSHA
	if len(shaShort) > 10 {
		shaShort = shaShort[:10]
	}
	if r.Label != "" {
		fmt.Fprintf(&b, "- **Label:** `%s`\n", r.Label)
	}
	fmt.Fprintf(&b, "- **Repository:** `%s` (`%s`)\n", r.RepoPath, shaShort)
	fmt.Fprintf(&b, "- **Model:** `%s` | **Reasoning Effort:** `%s`\n", r.Model, r.Effort)
	repeatsLabel := fmt.Sprintf("%d", r.Repeats)
	if r.Repeats <= 0 {
		repeatsLabel = "mixed"
	}
	fmt.Fprintf(&b, "- **Tasks:** %d | **Repeats:** %s | **Total Runs:** %d\n\n", r.TaskCount, repeatsLabel, len(r.Results))

	b.WriteString("## Cumulative Suite Totals (All Tasks × Repeats)\n\n")
	b.WriteString("| Arm | Pass | Compliant | Evictions (runs/events) | Steps | Calls | Uncached In | Cache Read | Total Prompt | Output (Think) | Raw (1:0:1) | Billed (1:0.05:1) | Gemini 4 (1:0.05:5) | Total Time |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, arm := range r.Arms {
		a := r.ByArm[arm].Totals
		fmt.Fprintf(&b, "| %s | %d/%d | %d/%d | %d/%d | %d | %d | %d | %d | %d | %d (%d) | %d | %.0f | %.0f | %.1fs |\n",
			arm, a.Passed, a.Runs, a.Compliant, a.Runs,
			a.CacheEvictionRuns, a.CacheEvictionEvents,
			a.LLMSteps, a.ToolCalls,
			a.InputTokens, a.CacheReadTokens, a.TotalPromptTokens,
			a.OutputTokens, a.ThinkingTokens,
			a.RawTokens, a.Billed95Tokens, a.Gemini4Tokens, a.DurationSeconds)
	}

	if nat, ok := r.ByArm["native"]; ok {
		if cm, ok2 := r.ByArm["codemode"]; ok2 {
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
			b.WriteString("\n### Cumulative Delta (`codemode` vs. `native`)\n")
			fmt.Fprintf(&b, "- Total Prompt: %s (`%d -> %d`)\n", fmtDelta(float64(nat.Totals.TotalPromptTokens), float64(cm.Totals.TotalPromptTokens)), nat.Totals.TotalPromptTokens, cm.Totals.TotalPromptTokens)
			fmt.Fprintf(&b, "- Uncached In: %s (`%d -> %d`)\n", fmtDelta(float64(nat.Totals.InputTokens), float64(cm.Totals.InputTokens)), nat.Totals.InputTokens, cm.Totals.InputTokens)
			fmt.Fprintf(&b, "- Raw (1:0:1): %s (`%d -> %d`)\n", fmtDelta(float64(nat.Totals.RawTokens), float64(cm.Totals.RawTokens)), nat.Totals.RawTokens, cm.Totals.RawTokens)
			fmt.Fprintf(&b, "- Billed (1:0.05:1): %s (`%.0f -> %.0f`)\n", fmtDelta(nat.Totals.Billed95Tokens, cm.Totals.Billed95Tokens), nat.Totals.Billed95Tokens, cm.Totals.Billed95Tokens)
			fmt.Fprintf(&b, "- Gemini 4 (1:0.05:5): %s (`%.0f -> %.0f`)\n", fmtDelta(nat.Totals.Gemini4Tokens, cm.Totals.Gemini4Tokens), nat.Totals.Gemini4Tokens, cm.Totals.Gemini4Tokens)
			fmt.Fprintf(&b, "- Steps / Calls: **`%d -> %d` steps** | **`%d -> %d` calls**\n", nat.Totals.LLMSteps, cm.Totals.LLMSteps, nat.Totals.ToolCalls, cm.Totals.ToolCalls)
			fmt.Fprintf(&b, "- Total Time: %s (`%.1fs -> %.1fs`)\n", fmtDelta(nat.Totals.DurationSeconds, cm.Totals.DurationSeconds), nat.Totals.DurationSeconds, cm.Totals.DurationSeconds)
		}
	}

	if r.Repeats > 1 && hasPerSuiteSpread(r) {
		b.WriteString("\n## Per-Repeat Suite Bundle Spread (Mean / Median / Min–Max)\n\n")
		b.WriteString("| Arm | Total Prompt | Raw (1:0:1) | Billed (1:0.05:1) | Gemini 4 (1:0.05:5) | Time |\n")
		b.WriteString("|---|---:|---:|---:|---:|---:|\n")
		fmtStats := func(s WorktreeMetricStats) string {
			return fmt.Sprintf("%.0f / %.0f (%.0f–%.0f)", s.Mean, s.Median, s.Min, s.Max)
		}
		for _, arm := range r.Arms {
			s := r.ByArm[arm]
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %.1fs / %.1fs (%.1f–%.1fs) |\n",
				arm,
				fmtStats(s.TotalPromptPerSuite),
				fmtStats(s.RawPerSuite),
				fmtStats(s.Billed95PerSuite),
				fmtStats(s.Gemini4PerSuite),
				s.DurationPerSuite.Mean, s.DurationPerSuite.Median, s.DurationPerSuite.Min, s.DurationPerSuite.Max)
		}
	}

	b.WriteString("\n## Per-Task Means\n\n")
	b.WriteString("| Task | Arm | Pass | Evictions | Steps | Calls | Total Prompt | Uncached In | Cache Read | Raw (1:0:1) | Billed (1:0.05:1) | Gemini 4 (1:0.05:5) | Time |\n")
	b.WriteString("|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, ts := range r.ByTask {
		for _, arm := range r.Arms {
			a, ok := ts.ByArm[arm]
			if !ok || a.Runs == 0 {
				continue
			}
			div := math.Max(float64(a.Runs), 1)
			fmt.Fprintf(&b, "| `%s` | %s | %d/%d | %d/%d | %.1f | %.1f | %.0f | %.0f | %.0f | %.0f | %.0f | %.0f | %.1fs |\n",
				ts.TaskID, arm, a.Passed, a.Runs, a.CacheEvictionRuns, a.CacheEvictionEvents,
				float64(a.LLMSteps)/div, float64(a.ToolCalls)/div,
				float64(a.TotalPromptTokens)/div, float64(a.InputTokens)/div, float64(a.CacheReadTokens)/div,
				float64(a.RawTokens)/div, a.Billed95Tokens/div, a.Gemini4Tokens/div, a.DurationSeconds/div)
		}
	}

	var evictionNotes []string
	for _, res := range r.Results {
		if res.Metrics.CacheEvictionCount > 0 {
			evictionNotes = append(evictionNotes, fmt.Sprintf("- `%s` (`%s`): %d event(s) at step(s) %v",
				res.RunID, res.Arm, res.Metrics.CacheEvictionCount, res.Metrics.CacheEvictionSteps))
		}
	}
	if len(evictionNotes) > 0 {
		b.WriteString("\n## Cache Eviction / Compaction Alerts\n\n")
		for _, line := range evictionNotes {
			b.WriteString(line + "\n")
		}
	}

	var toolErrorNotes []string
	for _, res := range r.Results {
		if res.Metrics.ToolErrors > 0 {
			toolErrorNotes = append(toolErrorNotes, fmt.Sprintf("- `%s` (`%s`): %d tool error(s)",
				res.RunID, res.Arm, res.Metrics.ToolErrors))
		}
	}
	if len(toolErrorNotes) > 0 {
		b.WriteString("\n## Tool Error Alerts\n\n")
		for _, line := range toolErrorNotes {
			b.WriteString(line + "\n")
		}
	}

	return b.String()
}
