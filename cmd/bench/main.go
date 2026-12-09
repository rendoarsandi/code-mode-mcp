package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"code-mode-mcp/bench"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}
	sub := os.Args[1]
	switch sub {
	case "offline":
		runOfflineCLI(os.Args[2:])
	case "mcp":
		runMCPCLI(os.Args[2:])
	case "live":
		runLiveCLI(os.Args[2:])
	case "-h", "--help", "help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", sub)
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println(`code-mode-bench — Accuracy & Token Usage Benchmark Suite for code-mode-mcp

Subcommands:
  offline   Run deterministic offline tool-accuracy & native-vs-code-mode token benchmarks.
  mcp       Start the Live A/B Benchmark MCP Server (stdio JSON-RPC) — zero LLM API keys needed!
  live      Run the headless CLI live A/B runner (supports -provider mock|openai|anthropic|gemini).

Examples:
  go run ./cmd/bench offline
  go run ./cmd/bench offline -json bench-offline.json
  go run ./cmd/bench mcp -server ./bin/code-mode-mcp -results .bench-results.json
  go run ./cmd/bench live -provider mock -arms native,hybrid`)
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

func runOfflineCLI(args []string) {
	fs := flag.NewFlagSet("offline", flag.ExitOnError)
	serverBin := fs.String("server", "", "Path to prebuilt code-mode-mcp binary (auto-built if empty)")
	jsonOut := fs.String("json", "", "Optional path to write full JSON benchmark report")
	_ = fs.Parse(args)

	bin, cleanup, err := bench.BuildOrFindServer(findRepoRoot(), *serverBin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	defer cleanup()

	rep, err := bench.RunOfflineBenchmark(bin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	fmt.Print(bench.FormatOfflineMarkdown(rep))

	if *jsonOut != "" {
		b, _ := json.MarshalIndent(rep, "", "  ")
		if err := os.WriteFile(*jsonOut, b, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "failed writing json report: %v\n", err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "Wrote JSON report to %s\n", *jsonOut)
	}

	if rep.AccuracyPassed != rep.AccuracyTotal {
		os.Exit(2)
	}
}

func runMCPCLI(args []string) {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	serverBin := fs.String("server", "", "Path to prebuilt code-mode-mcp binary (auto-built if empty)")
	resultsPath := fs.String("results", ".bench-results.json", "Path to persist live A/B run results JSON")
	_ = fs.Parse(args)

	bin, cleanup, err := bench.BuildOrFindServer(findRepoRoot(), *serverBin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	defer cleanup()

	srv := bench.NewMCPBenchServer(bin, *resultsPath)
	if err := srv.ServeStdio(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "mcp server error: %v\n", err)
		os.Exit(1)
	}
}

func runLiveCLI(args []string) {
	fs := flag.NewFlagSet("live", flag.ExitOnError)
	serverBin := fs.String("server", "", "Path to prebuilt code-mode-mcp binary (auto-built if empty)")
	provider := fs.String("provider", "mock", "LLM provider: mock, openai, anthropic, gemini")
	model := fs.String("model", "mock-deterministic", "Model ID (required for non-mock providers)")
	baseURL := fs.String("base-url", "", "Optional custom API base URL")
	apiKey := fs.String("api-key", "", "Optional API key (defaults to provider env var)")
	armsCSV := fs.String("arms", "native,hybrid", "Comma-separated arms: native,hybrid,codemode")
	tasksCSV := fs.String("tasks", "", "Optional comma-separated task IDs (default: all)")
	label := fs.String("label", "", "Optional experiment label")
	maxTurns := fs.Int("max-turns", 20, "Max turns per task")
	jsonOut := fs.String("json", "", "Optional path to write JSON report")
	_ = fs.Parse(args)

	bin, cleanup, err := bench.BuildOrFindServer(findRepoRoot(), *serverBin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	defer cleanup()

	var arms []string
	for _, a := range strings.Split(*armsCSV, ",") {
		if t := strings.TrimSpace(a); t != "" {
			arms = append(arms, t)
		}
	}
	var taskIDs []string
	if strings.TrimSpace(*tasksCSV) != "" {
		for _, id := range strings.Split(*tasksCSV, ",") {
			if t := strings.TrimSpace(id); t != "" {
				taskIDs = append(taskIDs, t)
			}
		}
	}

	records, err := bench.RunLiveSuite(context.Background(), bench.LiveConfig{
		ServerBin: bin,
		Provider:  *provider,
		Model:     *model,
		BaseURL:   *baseURL,
		APIKey:    *apiKey,
		Label:     *label,
		Arms:      arms,
		TaskIDs:   taskIDs,
		MaxTurns:  *maxTurns,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "live benchmark error: %v\n", err)
		os.Exit(1)
	}
	fmt.Print(bench.FormatLiveABMarkdown(records))

	if *jsonOut != "" {
		b, _ := json.MarshalIndent(records, "", "  ")
		if err := os.WriteFile(*jsonOut, b, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "failed writing json report: %v\n", err)
			os.Exit(1)
		}
	}
}
