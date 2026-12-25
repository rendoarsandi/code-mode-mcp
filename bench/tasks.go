package bench

import (
	"fmt"
	"strings"
	"time"
)

// GradeResult is the automated verification output for a live benchmark task.
type GradeResult struct {
	Passed  bool    `json:"passed"`
	Score   float64 `json:"score"` // 0.0 to 1.0
	Details string  `json:"details"`
}

// BenchTask defines an end-to-end live benchmark task with an isolated fixture
// setup and deterministic automated grader.
type BenchTask struct {
	ID         string
	Title      string
	Category   string
	WithTaxBug bool
	Prompt     string
	Grade      func(ws *NativeWorkspace, gt *FixtureGroundTruth, finalAnswer string) GradeResult
}

// DefaultTasks returns the curated end-to-end A/B benchmark suite.
func DefaultTasks() []BenchTask {
	return []BenchTask{
		{
			ID:         "audit-callers",
			Title:      "Cross-file caller audit with comment/string decoys",
			Category:   "navigation",
			WithTaxBug: false,
			Prompt: `Audit this repository and find every real function/method that directly CALLS billing.ChargePayment (do NOT include comments, string literals, or the definition of ChargePayment itself).
Return the exact list of "file:function" entries in your final answer.`,
			Grade: func(ws *NativeWorkspace, gt *FixtureGroundTruth, answer string) GradeResult {
				required := []string{"CreateOrder", "RetryCharge", "RenewMonthly", "HandleManualCapture"}
				forbidden := []string{"DescribeChargeFlow"}
				hits := 0
				var missing []string
				for _, fn := range required {
					if strings.Contains(answer, fn) {
						hits++
					} else {
						missing = append(missing, fn)
					}
				}
				var falsePos []string
				for _, bad := range forbidden {
					if strings.Contains(answer, bad) {
						falsePos = append(falsePos, bad)
					}
				}
				score := float64(hits) / float64(len(required))
				if len(falsePos) > 0 {
					score *= 0.5
				}
				passed := len(missing) == 0 && len(falsePos) == 0
				details := fmt.Sprintf("matched %d/%d callers", hits, len(required))
				if len(missing) > 0 {
					details += "; missing=" + strings.Join(missing, ",")
				}
				if len(falsePos) > 0 {
					details += "; falsePos(decoy)=" + strings.Join(falsePos, ",")
				}
				return GradeResult{Passed: passed, Score: score, Details: details}
			},
		},
		{
			ID:         "bugfix-large-file",
			Title:      "Fix sales-tax bug inside ~550-line OrderService",
			Category:   "bugfix",
			WithTaxBug: true,
			Prompt: `Tests are currently failing in internal/orders (sales tax calculation is off by a factor of 10 in OrderService).
Locate the bug, fix it cleanly without breaking other behavior, run go test ./... to confirm all tests pass, and summarize the fix in your final answer.`,
			Grade: func(ws *NativeWorkspace, gt *FixtureGroundTruth, answer string) GradeResult {
				out, err := ws.RunCommand("go test ./...", 45*time.Second)
				if err != nil {
					return GradeResult{Passed: false, Score: 0, Details: "go test exec error: " + err.Error()}
				}
				if !strings.HasPrefix(out, "exit 0") {
					return GradeResult{Passed: false, Score: 0, Details: "go test failed:\n" + trimForGrade(out, 400)}
				}
				return GradeResult{Passed: true, Score: 1.0, Details: "go test ./... passed after bugfix"}
			},
		},
		{
			ID:         "bulk-refactor-12",
			Title:      "Rename LegacyConfig -> RuntimeConfig across 14 Go files",
			Category:   "refactor",
			WithTaxBug: false,
			Prompt: `Rename every occurrence of LegacyConfig to RuntimeConfig (including DefaultLegacyConfig -> DefaultRuntimeConfig) across the entire Go codebase.
Verify that zero occurrences of LegacyConfig remain and that go test ./... passes, then summarize the changes.`,
			Grade: func(ws *NativeWorkspace, gt *FixtureGroundTruth, answer string) GradeResult {
				rem, _ := ws.Grep("LegacyConfig", "**/*.go", 20)
				testOut, _ := ws.RunCommand("go test ./...", 45*time.Second)
				noRem := rem == "(no matches)"
				testsOK := strings.HasPrefix(testOut, "exit 0")
				switch {
				case noRem && testsOK:
					return GradeResult{Passed: true, Score: 1.0, Details: "0 LegacyConfig refs remain and go test ./... passes"}
				case noRem && !testsOK:
					return GradeResult{Passed: false, Score: 0.4, Details: "0 LegacyConfig refs remain, but go test failed: " + trimForGrade(testOut, 300)}
				case !noRem && testsOK:
					return GradeResult{Passed: false, Score: 0.5, Details: "go test passes, but LegacyConfig still present: " + trimForGrade(rem, 300)}
				default:
					return GradeResult{Passed: false, Score: 0.0, Details: "LegacyConfig remains and go test failed"}
				}
			},
		},
		{
			ID:         "multi-lang-trace",
			Title:      "Multi-language tax & overload discovery (Go/TS/Py/Rust/Smali)",
			Category:   "discovery",
			WithTaxBug: false,
			Prompt: `Inspect the multi-language files in this repo (internal/config/config.go, web/client.ts, scripts/reconcile.py, native/pricing.rs, android/PaymentHelper.smali) and answer:
1. What is the shared tax basis points constant value across Go, TypeScript, and Python?
2. What is the exact Rust struct name in native/pricing.rs?
3. What are the two overloaded compute(...) method signatures in android/PaymentHelper.smali?`,
			Grade: func(ws *NativeWorkspace, gt *FixtureGroundTruth, answer string) GradeResult {
				checks := []struct {
					label string
					sub   string
				}{
					{"tax_bp=825", "825"},
					{"rust_struct", "TaxCalculator"},
					{"smali_int", "compute(I)I"},
					{"smali_str", "compute(Ljava/lang/String;)V"},
				}
				hits := 0
				var missing []string
				for _, c := range checks {
					if strings.Contains(answer, c.sub) {
						hits++
					} else {
						missing = append(missing, c.label)
					}
				}
				score := float64(hits) / float64(len(checks))
				passed := len(missing) == 0
				details := fmt.Sprintf("matched %d/%d facts", hits, len(checks))
				if len(missing) > 0 {
					details += "; missing=" + strings.Join(missing, ",")
				}
				return GradeResult{Passed: passed, Score: score, Details: details}
			},
		},
	}
}

func FindTask(id string) (BenchTask, bool) {
	for _, t := range DefaultTasks() {
		if t.ID == id {
			return t, true
		}
	}
	return BenchTask{}, false
}

func trimForGrade(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

// ArmPolicyPrompt returns the system instructions for each benchmark arm.
func ArmPolicyPrompt(arm string) string {
	switch arm {
	case "native":
		return "You are solving a coding task using ONLY standard native tools (read_file, glob, grep, edit_file, write_file, run_command). Be accurate and concise."
	case "hybrid":
		return `You are solving a coding task using the Hybrid Code Mode policy:
- Use code_read for 3+ files, repo discovery, cross-file grep/grepFn/findSymbol/callers, and large files (fs.readSmart/fs.symbols/fs.readFn); batch discovery into 1-2 scripts, use fs.readMany for <=8KB or JS filtering, and split >8KB full files into parallel code_read calls in the same turn.
- Use native read_file for 1-2 small known files, native edit_file/write_file for 1-9 file edits, native run_command for builds/tests, and code_exec (diffMode: "stat") only for 10+ file bulk refactors.
Be accurate and concise.`
	case "codemode":
		return `You are solving a coding task using the Code Mode policy (code_read for read-only discovery/reads, code_exec for atomic edits and shell):
- Batch discovery and search (fs.grepMany, fs.grepFn, fs.findSymbol, fs.callers, fs.readSmart, fs.readFn) into 1-2 code_read scripts; use fs.readMany for <=8KB or JS filtering, and split >8KB full files into parallel code_read calls in the same turn.
- Batch edits into code_exec with diffMode: "stat", using fs.replaceAll for renames/multi-file replacements and passing Go/backtick/multiline files via files: [{path,content}] or vars + fs.write.
Be accurate and concise.`
	default:
		return "Solve the task accurately and concisely using the available tools."
	}
}
