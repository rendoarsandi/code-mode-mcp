package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"code-mode-mcp/bench"
)

type benchDeps struct {
	buildOrFindServer        func(repoRoot, serverBin string) (string, func(), error)
	runOfflineBenchmark      func(serverBin string) (*bench.OfflineReport, error)
	formatOfflineMarkdown    func(r *bench.OfflineReport) string
	serveMCP                 func(serverBin, resultsPath string, in io.Reader, out io.Writer) error
	runLiveSuite             func(ctx context.Context, cfg bench.LiveConfig) ([]bench.LiveRunRecord, error)
	formatLiveABMarkdown     func(records []bench.LiveRunRecord) string
	runWorktreeAB            func(ctx context.Context, cfg bench.WorktreeBenchConfig) ([]bench.WorktreeRunResult, error)
	formatWorktreeABMarkdown func(results []bench.WorktreeRunResult) string
}

func defaultBenchDeps() benchDeps {
	return benchDeps{
		buildOrFindServer:     bench.BuildOrFindServer,
		runOfflineBenchmark:   bench.RunOfflineBenchmark,
		formatOfflineMarkdown: bench.FormatOfflineMarkdown,
		serveMCP: func(serverBin, resultsPath string, in io.Reader, out io.Writer) error {
			return bench.NewMCPBenchServer(serverBin, resultsPath).ServeStdio(in, out)
		},
		runLiveSuite:             bench.RunLiveSuite,
		formatLiveABMarkdown:     bench.FormatLiveABMarkdown,
		runWorktreeAB:            bench.RunWorktreeAB,
		formatWorktreeABMarkdown: bench.FormatWorktreeABMarkdown,
	}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, defaultBenchDeps()))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer, deps benchDeps) int {
	if len(args) < 1 {
		printUsage(stdout)
		return 1
	}
	sub := args[0]
	switch sub {
	case "offline":
		return runOfflineCLI(args[1:], stdout, stderr, deps)
	case "mcp":
		return runMCPCLI(args[1:], stdin, stdout, stderr, deps)
	case "live":
		return runLiveCLI(args[1:], stdout, stderr, deps)
	case "worktree":
		return runWorktreeCLI(args[1:], stdout, stderr, deps)
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown subcommand %q\n\n", sub)
		printUsage(stdout)
		return 1
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `code-mode-bench — Accuracy & Token Usage Benchmark Suite for code-mode-mcp

Subcommands:
  offline   Run deterministic offline tool-accuracy & native-vs-code-mode token benchmarks.
  mcp       Start the Live A/B Benchmark MCP Server (stdio JSON-RPC) — zero LLM API keys needed!
  live      Run the headless CLI live A/B dry-run runner (supports -provider mock; API-key providers disabled).
  worktree  Run an automated apples-to-apples A/B benchmark in temporary git worktrees via agy CLI.

Examples:
  go run ./cmd/bench offline
  go run ./cmd/bench offline -json bench-offline.json
  go run ./cmd/bench mcp -server ./bin/code-mode-mcp -results .bench-results.json
  go run ./cmd/bench live -provider mock -arms native,hybrid
  go run ./cmd/bench worktree -repo /path/to/repo -model gemini-4-neon-low -effort low -arms native,hybrid -prompt "..." -verify "go test ./..."`)
}

func findRepoRoot() string {
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	dir := wd
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return wd
		}
		dir = parent
	}
}

func writeJSONReport(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

func parseDelimitedFlag(raw, sep string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, sep) {
		if t := strings.TrimSpace(part); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func runOfflineCLI(args []string, stdout, stderr io.Writer, deps benchDeps) int {
	fs := flag.NewFlagSet("offline", flag.ContinueOnError)
	fs.SetOutput(stderr)
	serverBin := fs.String("server", "", "Path to prebuilt code-mode-mcp binary (auto-built if empty)")
	jsonOut := fs.String("json", "", "Optional path to write full JSON benchmark report")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}

	bin, cleanup, err := deps.buildOrFindServer(findRepoRoot(), *serverBin)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	if cleanup != nil {
		defer cleanup()
	}

	rep, err := deps.runOfflineBenchmark(bin)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	fmt.Fprint(stdout, deps.formatOfflineMarkdown(rep))

	if *jsonOut != "" {
		if err := writeJSONReport(*jsonOut, rep); err != nil {
			fmt.Fprintf(stderr, "failed writing json report: %v\n", err)
			return 1
		}
		fmt.Fprintf(stderr, "Wrote JSON report to %s\n", *jsonOut)
	}

	if rep.AccuracyPassed != rep.AccuracyTotal {
		return 2
	}
	return 0
}

func runMCPCLI(args []string, stdin io.Reader, stdout, stderr io.Writer, deps benchDeps) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	serverBin := fs.String("server", "", "Path to prebuilt code-mode-mcp binary (auto-built if empty)")
	resultsPath := fs.String("results", ".bench-results.json", "Path to persist live A/B run results JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}

	bin, cleanup, err := deps.buildOrFindServer(findRepoRoot(), *serverBin)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	if cleanup != nil {
		defer cleanup()
	}

	if err := deps.serveMCP(bin, *resultsPath, stdin, stdout); err != nil {
		fmt.Fprintf(stderr, "mcp server error: %v\n", err)
		return 1
	}
	return 0
}

func runLiveCLI(args []string, stdout, stderr io.Writer, deps benchDeps) int {
	fs := flag.NewFlagSet("live", flag.ContinueOnError)
	fs.SetOutput(stderr)
	serverBin := fs.String("server", "", "Path to prebuilt code-mode-mcp binary (auto-built if empty)")
	provider := fs.String("provider", "mock", "LLM provider: mock (direct API-key providers are disabled; use 'mcp' subcommand)")
	model := fs.String("model", "mock-deterministic", "Model label for report metadata")
	armsCSV := fs.String("arms", "native,hybrid", "Comma-separated arms: native,hybrid,codemode")
	tasksCSV := fs.String("tasks", "", "Optional comma-separated task IDs (default: all)")
	label := fs.String("label", "", "Optional experiment label")
	maxTurns := fs.Int("max-turns", 20, "Max turns per task")
	jsonOut := fs.String("json", "", "Optional path to write JSON report")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}

	bin, cleanup, err := deps.buildOrFindServer(findRepoRoot(), *serverBin)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	if cleanup != nil {
		defer cleanup()
	}

	arms := parseDelimitedFlag(*armsCSV, ",")
	taskIDs := parseDelimitedFlag(*tasksCSV, ",")

	records, err := deps.runLiveSuite(context.Background(), bench.LiveConfig{
		ServerBin: bin,
		Provider:  *provider,
		Model:     *model,
		Label:     *label,
		Arms:      arms,
		TaskIDs:   taskIDs,
		MaxTurns:  *maxTurns,
	})
	if err != nil {
		fmt.Fprintf(stderr, "live benchmark error: %v\n", err)
		return 1
	}
	fmt.Fprint(stdout, deps.formatLiveABMarkdown(records))

	if *jsonOut != "" {
		if err := writeJSONReport(*jsonOut, records); err != nil {
			fmt.Fprintf(stderr, "failed writing json report: %v\n", err)
			return 1
		}
	}
	return 0
}

func runWorktreeCLI(args []string, stdout, stderr io.Writer, deps benchDeps) int {
	fs := flag.NewFlagSet("worktree", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repoPath := fs.String("repo", "", "Path to target git repository (required)")
	gitRef := fs.String("ref", "HEAD", "Git ref/commit/branch to detach worktrees at (default HEAD)")
	model := fs.String("model", "gemini-4-neon-low", "Model ID for agy CLI (e.g. gemini-4-neon-low)")
	effort := fs.String("effort", "low", "Reasoning effort for agy CLI (none|low|medium|high|xhigh|max)")
	armsCSV := fs.String("arms", "native,hybrid", "Comma-separated arms: native,hybrid,codemode")
	taskID := fs.String("task-id", "worktree-task", "Task identifier for reporting")
	taskTitle := fs.String("task-title", "", "Optional human-readable task title")
	prompt := fs.String("prompt", "", "Task prompt text (or use -prompt-file)")
	promptFile := fs.String("prompt-file", "", "Optional path to file containing task prompt")
	verifyCmd := fs.String("verify", "", "Optional shell command run inside each arm's worktree to grade pass/fail")
	expectCSV := fs.String("expect", "", "Optional '||'-separated case-insensitive substrings required in the final answer")
	label := fs.String("label", "", "Optional experiment label")
	agyBin := fs.String("agy", "agy", "Path to agy CLI binary")
	timeout := fs.Duration("timeout", 5*time.Minute, "Per-arm timeout")
	patchDir := fs.String("save-patches", "", "Optional directory to save each arm's full git patch and final response")
	jsonOut := fs.String("json", "", "Optional path to write full JSON results")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}

	if strings.TrimSpace(*repoPath) == "" {
		fmt.Fprintln(stderr, "error: -repo is required")
		fs.Usage()
		return 1
	}
	taskPrompt := strings.TrimSpace(*prompt)
	if *promptFile != "" {
		raw, err := os.ReadFile(*promptFile)
		if err != nil {
			fmt.Fprintf(stderr, "error reading -prompt-file: %v\n", err)
			return 1
		}
		taskPrompt = strings.TrimSpace(string(raw))
	}
	if taskPrompt == "" {
		fmt.Fprintln(stderr, "error: -prompt or -prompt-file is required")
		fs.Usage()
		return 1
	}

	arms := parseDelimitedFlag(*armsCSV, ",")
	expect := parseDelimitedFlag(*expectCSV, "||")

	results, err := deps.runWorktreeAB(context.Background(), bench.WorktreeBenchConfig{
		RepoPath:         *repoPath,
		GitRef:           *gitRef,
		TaskID:           *taskID,
		TaskTitle:        *taskTitle,
		Prompt:           taskPrompt,
		VerifyCmd:        *verifyCmd,
		ExpectSubstrings: expect,
		Arms:             arms,
		Model:            *model,
		Effort:           *effort,
		Label:            *label,
		AgyBin:           *agyBin,
		Timeout:          *timeout,
		PatchDir:         *patchDir,
		Progress:         stderr,
	})
	if err != nil {
		fmt.Fprintf(stderr, "worktree benchmark error: %v\n", err)
		return 1
	}

	fmt.Fprint(stdout, deps.formatWorktreeABMarkdown(results))

	if *jsonOut != "" {
		if err := writeJSONReport(*jsonOut, results); err != nil {
			fmt.Fprintf(stderr, "failed writing json report: %v\n", err)
			return 1
		}
		fmt.Fprintf(stderr, "Wrote JSON report to %s\n", *jsonOut)
	}
	return 0
}
