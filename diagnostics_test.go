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

func TestCodeExecSyntaxChecksSkippedUnderDiffModeNone(t *testing.T) {
	dir := t.TempDir()
	allowShell := false

	res := runCodeExec(ExecRequest{
		Cwd:        dir,
		DiffMode:   "none",
		AllowShell: &allowShell,
		Code: `
			fs.write("broken.go", "package demo\nfunc f( {\n");
			fs.write("bad.json", "{\"a\": 1,}");
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	if len(res.EditedFiles) != 2 {
		t.Fatalf("expected 2 edited files, got %v", res.EditedFiles)
	}
	if len(res.Diffs) != 0 {
		t.Fatalf("expected 0 diffs with diffMode=none, got %v", res.Diffs)
	}
	if len(res.SyntaxWarnings) != 0 {
		t.Fatalf("expected 0 syntax warnings with diffMode=none, got %v", res.SyntaxWarnings)
	}

	// Partial-commit error path (atomic: false) also respects diffMode: "none" vs default.
	atomicFalse := false
	resPartialNone := runCodeExec(ExecRequest{
		Cwd:        dir,
		DiffMode:   "none",
		Atomic:     &atomicFalse,
		AllowShell: &allowShell,
		Code: `
			fs.write("partial_none.go", "package demo\nfunc broken( {\n");
			throw new Error("boom");
		`,
	})
	if resPartialNone.Error == "" {
		t.Fatalf("expected script error on partial commit")
	}
	if len(resPartialNone.SyntaxWarnings) != 0 {
		t.Fatalf("expected 0 syntax warnings on partial commit with diffMode=none, got %v", resPartialNone.SyntaxWarnings)
	}

	resPartialAuto := runCodeExec(ExecRequest{
		Cwd:        dir,
		Atomic:     &atomicFalse,
		AllowShell: &allowShell,
		Code: `
			fs.write("partial_auto.go", "package demo\nfunc broken( {\n");
			throw new Error("boom");
		`,
	})
	if resPartialAuto.Error == "" {
		t.Fatalf("expected script error on partial commit")
	}
	if len(resPartialAuto.SyntaxWarnings) != 1 || !strings.Contains(resPartialAuto.SyntaxWarnings[0], "partial_auto.go") {
		t.Fatalf("expected 1 syntax warning on partial commit with default diffMode, got %v", resPartialAuto.SyntaxWarnings)
	}
}

func TestCodeExecSyntaxCheckFileCapAndNonEligibleExclusion(t *testing.T) {
	dir := t.TempDir()
	allowShell := false

	// 1. 25 non-Go/JSON files (.txt, .md) plus an empty .go and >1 MiB .go must not consume
	// the 20-file syntax check budget for subsequent eligible .go and .json files.
	var sb strings.Builder
	for i := range 25 {
		if i%2 == 0 {
			fmt.Fprintf(&sb, "fs.write(\"note_%02d.txt\", \"hello %d\\n\");\n", i, i)
		} else {
			fmt.Fprintf(&sb, "fs.write(\"doc_%02d.md\", \"# title %d\\n\");\n", i, i)
		}
	}
	sb.WriteString("fs.write(\"empty.go\", \"\");\n")
	sb.WriteString("fs.write(\"huge.go\", \"package demo\\n// \" + \"x\".repeat(1024*1024 + 64) + \"\\n\");\n")
	sb.WriteString("fs.write(\"late_broken.go\", \"package demo\\nfunc f( {\\n\");\n")
	sb.WriteString("fs.write(\"late_bad.json\", \"{\\\"x\\\": 1,}\");\n")

	resNonEligible := runCodeExec(ExecRequest{
		Cwd:        dir,
		DiffMode:   "auto",
		AllowShell: &allowShell,
		Code:       sb.String(),
	})
	if resNonEligible.Error != "" {
		t.Fatalf("unexpected error: %s", resNonEligible.Error)
	}
	if len(resNonEligible.SyntaxWarnings) != 2 {
		t.Fatalf("expected 2 syntax warnings after non-eligible edits, got %v", resNonEligible.SyntaxWarnings)
	}
	if !strings.Contains(resNonEligible.SyntaxWarnings[0], "late_broken.go") ||
		!strings.Contains(resNonEligible.SyntaxWarnings[1], "late_bad.json") {
		t.Fatalf("unexpected syntax warnings: %v", resNonEligible.SyntaxWarnings)
	}

	// 2. Exactly 20 eligible files are checked: a broken file at position 20 IS reported,
	// while broken files at positions 21 and 22 are skipped once the 20-file cap is reached.
	sb.Reset()
	for i := range maxSyntaxCheckFiles - 1 {
		if i%2 == 0 {
			fmt.Fprintf(&sb, "fs.write(\"cap_ok_%02d.go\", \"package demo\\nvar v%d = %d\\n\");\n", i, i, i)
		} else {
			fmt.Fprintf(&sb, "fs.write(\"cap_ok_%02d.json\", \"{\\\"n\\\": %d}\");\n", i, i)
		}
	}
	sb.WriteString("fs.write(\"cap_20th_broken.go\", \"package demo\\nfunc broken20( {\\n\");\n")
	sb.WriteString("fs.write(\"cap_21st_broken.go\", \"package demo\\nfunc broken21( {\\n\");\n")
	sb.WriteString("fs.write(\"cap_22nd_bad.json\", \"{\\\"k\\\": 1,}\");\n")

	resCap := runCodeExec(ExecRequest{
		Cwd:        dir,
		DiffMode:   "auto",
		AllowShell: &allowShell,
		Code:       sb.String(),
	})
	if resCap.Error != "" {
		t.Fatalf("unexpected error: %s", resCap.Error)
	}
	if len(resCap.SyntaxWarnings) != 1 || !strings.Contains(resCap.SyntaxWarnings[0], "cap_20th_broken.go") {
		t.Fatalf("expected only 20th eligible file warning, got %v", resCap.SyntaxWarnings)
	}

	// 3. 20 valid eligible files followed by broken 21st yields 0 warnings.
	sb.Reset()
	for i := range maxSyntaxCheckFiles {
		fmt.Fprintf(&sb, "fs.write(\"valid20_%02d.go\", \"package demo\\nvar x%d = %d\\n\");\n", i, i, i)
	}
	sb.WriteString("fs.write(\"after20_broken.go\", \"package demo\\nfunc brokenAfter20( {\\n\");\n")

	resAllValid20 := runCodeExec(ExecRequest{
		Cwd:        dir,
		DiffMode:   "stat",
		AllowShell: &allowShell,
		Code:       sb.String(),
	})
	if resAllValid20.Error != "" {
		t.Fatalf("unexpected error: %s", resAllValid20.Error)
	}
	if len(resAllValid20.SyntaxWarnings) != 0 {
		t.Fatalf("expected 0 warnings after 20 valid files, got %v", resAllValid20.SyntaxWarnings)
	}
}

func TestCodeExecSyntaxCheckByteBudget(t *testing.T) {
	dir := t.TempDir()
	allowShell := false

	// 1. Two valid 900 KiB Go files consume 1.8 MiB; a 3rd broken 300 KiB Go file would
	// exceed the 2 MiB budget and stops further parsing (including a small 4th broken file).
	resOverBudget := runCodeExec(ExecRequest{
		Cwd:        dir,
		DiffMode:   "auto",
		AllowShell: &allowShell,
		Code: `
			const pad900K = "package demo\n// " + "a".repeat(900*1024) + "\n";
			const bad300K = "package demo\n// " + "b".repeat(300*1024) + "\nfunc broken( {\n";
			fs.write("big1.go", pad900K);
			fs.write("big2.go", pad900K);
			fs.write("big3_broken.go", bad300K);
			fs.write("small4_broken.go", "package demo\nfunc smallBroken( {\n");
		`,
	})
	if resOverBudget.Error != "" {
		t.Fatalf("unexpected error: %s", resOverBudget.Error)
	}
	if len(resOverBudget.SyntaxWarnings) != 0 {
		t.Fatalf("expected 0 warnings once 2 MiB syntax budget is reached, got %v", resOverBudget.SyntaxWarnings)
	}

	// 2. Two valid 500 KiB Go files plus a broken 500 KiB Go file stay under 2 MiB (1.5 MiB)
	// and must still report the syntax warning.
	resWithinBudget := runCodeExec(ExecRequest{
		Cwd:        dir,
		DiffMode:   "auto",
		AllowShell: &allowShell,
		Code: `
			const pad500K = "package demo\n// " + "a".repeat(500*1024) + "\n";
			const bad500K = "package demo\n// " + "b".repeat(500*1024) + "\nfunc broken500( {\n";
			fs.write("med1.go", pad500K);
			fs.write("med2.go", pad500K);
			fs.write("med3_broken.go", bad500K);
		`,
	})
	if resWithinBudget.Error != "" {
		t.Fatalf("unexpected error: %s", resWithinBudget.Error)
	}
	if len(resWithinBudget.SyntaxWarnings) != 1 || !strings.Contains(resWithinBudget.SyntaxWarnings[0], "med3_broken.go") {
		t.Fatalf("expected 1 warning within 2 MiB budget, got %v", resWithinBudget.SyntaxWarnings)
	}
}
