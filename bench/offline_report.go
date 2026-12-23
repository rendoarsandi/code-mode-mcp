package bench

import (
	"fmt"
	"strings"
)

// FormatOfflineMarkdown renders the OfflineReport as clean GitHub-flavored Markdown.
func FormatOfflineMarkdown(r *OfflineReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# code-mode-mcp Offline Benchmark Report\n\n")
	fmt.Fprintf(&b, "- **Generated:** %s\n", r.GeneratedAt)
	fmt.Fprintf(&b, "- **Tool Accuracy:** %d/%d passed (avg F1 = %.3f)\n", r.AccuracyPassed, r.AccuracyTotal, r.AvgF1)
	fmt.Fprintf(&b, "- **Code Mode Target Scenarios Savings:** **%.1f%%** payload tokens (%d -> %d est. tokens) | **%.1f%%** cumulative multi-turn prompt tokens (%d -> %d est. tokens)\n\n",
		r.AvgPayloadSavingsPct, r.TotalNativePayloadTok, r.TotalCodeModePayloadTok,
		r.AvgMultiTurnSavingsPct, r.TotalNativeMultiTurnTok, r.TotalCodeModeMultiTurnTk)

	b.WriteString("## 1. Tool Accuracy (Deterministic Ground Truth)\n\n")
	b.WriteString("| Check | Status | Precision | Recall | F1 | Time | Details |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---|\n")
	for _, m := range r.Accuracy {
		status := "PASS"
		if !m.Passed {
			status = "FAIL"
		}
		fmt.Fprintf(&b, "| %s | %s | %.2f | %.2f | %.2f | %dms | %s |\n",
			m.Name, status, m.Precision, m.Recall, m.F1, m.Duration, m.Details)
	}

	b.WriteString("\n## 2. Token Efficiency (Native Baseline vs. Code Mode)\n\n")
	b.WriteString("| Scenario | Accurate | Calls (Nat -> CM) | Payload Est. Tokens (Nat -> CM) | Payload Saved | Multi-Turn Prompt Est. Tokens (Nat -> CM) | Multi-Turn Saved | Policy Winner |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---|\n")
	for _, sc := range r.TokenScenarios {
		acc := "PASS"
		if !sc.VerifiedAccurate {
			acc = "FAIL"
		}
		fmt.Fprintf(&b, "| %s | %s | %d -> %d | %d -> %d | %+.1f%% | %d -> %d | %+.1f%% | %s |\n",
			sc.Name, acc,
			sc.Native.ToolCalls, sc.CodeMode.ToolCalls,
			sc.Native.ToolResultTokens, sc.CodeMode.ToolResultTokens, sc.PayloadTokenSavingsPct,
			sc.Native.CumulativeInputTokens, sc.CodeMode.CumulativeInputTokens, sc.MultiTurnTokenSavingsPct,
			sc.RecommendedWinner)
	}
	b.WriteString("\n> *Note: Offline token counts use a deterministic BPE-like code estimator (`est. tokens`). For exact model-billed input/cached/output tokens and real agent retries, run the Live A/B benchmark via MCP (`code-mode-bench mcp`) or CLI (`code-mode-bench live`).*\n")
	return b.String()
}
