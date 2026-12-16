package main

import (
	"fmt"
	"strings"
	"testing"
)

func TestBoundedBufferOmittedManifestHighlightsSectionsAndSymbols(t *testing.T) {
	b := &boundedBuffer{limit: 2000}
	b.WriteString("=== header.go ===\n")
	for i := 1; i <= 40; i++ {
		b.WriteString(fmt.Sprintf("  %d: var line%d = %q\n", i, i, strings.Repeat("x", 30)))
	}
	b.WriteString("=== daily_metrics.go (1-120) ===\n")
	b.WriteString("  210: func (t *DailyPerformanceTracker) SetMode(mode string) {\n")
	for i := 1; i <= 40; i++ {
		b.WriteString(fmt.Sprintf("  %d: var mid%d = %q\n", i, i, strings.Repeat("y", 30)))
	}
	b.WriteString("=== telegram_commands.go (1-210) ===\n")
	b.WriteString("  15: type TradeAnalytics struct {\n")
	for i := 1; i <= 25; i++ {
		b.WriteString(fmt.Sprintf("  %d: var tail%d = %q\n", i, i, strings.Repeat("z", 20)))
	}
	b.WriteString("TAIL_SENTINEL=OK\n")

	stdout, truncated, total, shown, nextOff, fullText := b.Render()
	if !truncated {
		t.Fatalf("expected truncated output")
	}
	if len(stdout) > 2000 {
		t.Fatalf("rendered stdout (%d bytes) exceeded limit 2000:\n%s", len(stdout), stdout)
	}
	if total <= shown || nextOff <= 0 || len(fullText) != total {
		t.Fatalf("unexpected truncation metadata: total=%d shown=%d nextOff=%d full=%d", total, shown, nextOff, len(fullText))
	}
	for _, want := range []string{
		"bytes omitted (",
		"lines) | missed:",
		"=== daily_metrics.go (1-120) ===",
		"=== telegram_commands.go (1-210) ===",
		"func (t *DailyPerformanceTracker) SetMode(mode string)",
		"TAIL_SENTINEL=OK",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("expected %q in truncated stdout, got:\n%s", want, stdout)
		}
	}
}

func TestCodeExecGoAndJSONSyntaxWarnings(t *testing.T) {
	dir := t.TempDir()

	// 1. Broken Go file (unescaped newline inside Go string literal) triggers syntax warning + JS hint
	resBadGo := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: "fs.write(\"broken.go\", \"package demo\\nimport \\\"fmt\\\"\\nfunc f() { fmt.Printf(\\\"hi\\nworld\\\") }\\n\");",
	})
	if resBadGo.Error != "" {
		t.Fatalf("expected non-blocking syntax warning, got hard error: %s", resBadGo.Error)
	}
	if len(resBadGo.SyntaxWarnings) != 1 {
		t.Fatalf("expected 1 Go syntax warning, got %v", resBadGo.SyntaxWarnings)
	}
	if !strings.Contains(resBadGo.SyntaxWarnings[0], "broken.go") || !strings.Contains(resBadGo.SyntaxWarnings[0], "String.raw") {
		t.Fatalf("expected broken.go + String.raw hint, got: %q", resBadGo.SyntaxWarnings[0])
	}
	formatted := formatExecResult(resBadGo)
	if !strings.Contains(formatted, "[SYNTAX WARNINGS (1)") {
		t.Fatalf("expected formatted output to include SYNTAX WARNINGS block:\n%s", formatted)
	}

	// 2. Valid Go file using String.raw produces zero syntax warnings
	resGoodGo := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: "fs.write(\"good.go\", String.raw`package demo\nimport \"fmt\"\nfunc f() { fmt.Printf(\"hi\\nworld\") }\n`);",
	})
	if resGoodGo.Error != "" || len(resGoodGo.SyntaxWarnings) != 0 {
		t.Fatalf("expected clean Go write with 0 warnings, got err=%q warnings=%v", resGoodGo.Error, resGoodGo.SyntaxWarnings)
	}

	// 3. Invalid JSON file triggers syntax warning even in dryRun preview
	resBadJSON := runCodeExec(ExecRequest{
		Cwd:    dir,
		DryRun: true,
		Code:   "fs.write(\"bad.json\", \"{\\\"a\\\": 1,}\");",
	})
	if resBadJSON.Error != "" {
		t.Fatalf("unexpected error: %s", resBadJSON.Error)
	}
	if len(resBadJSON.SyntaxWarnings) != 1 || !strings.Contains(resBadJSON.SyntaxWarnings[0], "bad.json: invalid JSON") {
		t.Fatalf("expected invalid JSON warning in dryRun, got %v", resBadJSON.SyntaxWarnings)
	}
}
