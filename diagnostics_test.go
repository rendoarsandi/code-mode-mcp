package main

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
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

func TestCodeExecParallelSyntaxCheckOrderAndCaps(t *testing.T) {
	dir := t.TempDir()
	allowShell := false

	// 1. Order preservation + 10-warning cap + 20-file cap + String.raw hint under parallel workers.
	// Create 25 eligible files in reverse-lexicographical names so deterministic s.originalOrder
	// is clearly distinct from sorted order:
	// - First 20 eligible files include 12 broken files (mix of .go with unterminated string, .go syntax error, .json error)
	//   and 8 valid files, interspersed with non-eligible .txt files.
	// - Files 21..25 are broken but must be skipped by the 20-file cap.
	var js strings.Builder
	var wantOrder []string
	for i := range 25 {
		// Interleave a non-eligible file every 3rd entry to ensure it does not consume the 20-file cap.
		if i%3 == 0 {
			fmt.Fprintf(&js, "fs.write(\"note_%02d.txt\", \"not checked %d\\n\");\n", i, i)
		}
		nameIdx := 99 - i // descending names to verify insertion order, not alphabetical order
		switch {
		case i < 20 && i%5 == 0:
			name := fmt.Sprintf("z_%02d_unterm.go", nameIdx)
			fmt.Fprintf(&js, "fs.write(%q, \"package demo\\nfunc f() { _ = \\\"hi\\nworld\\\" }\\n\");\n", name)
			wantOrder = append(wantOrder, name)
		case i < 20 && i%2 == 1:
			if i%4 == 1 {
				name := fmt.Sprintf("z_%02d_bad.json", nameIdx)
				fmt.Fprintf(&js, "fs.write(%q, \"{\\\"k\\\": 1,}\");\n", name)
				wantOrder = append(wantOrder, name)
			} else {
				name := fmt.Sprintf("z_%02d_syntax.go", nameIdx)
				fmt.Fprintf(&js, "fs.write(%q, \"package demo\\nfunc broken( {\\n\");\n", name)
				wantOrder = append(wantOrder, name)
			}
		case i < 20:
			name := fmt.Sprintf("z_%02d_ok.go", nameIdx)
			fmt.Fprintf(&js, "fs.write(%q, \"package demo\\nvar ok%d = %d\\n\");\n", name, i, i)
		default:
			name := fmt.Sprintf("z_%02d_after_cap.go", nameIdx)
			fmt.Fprintf(&js, "fs.write(%q, \"package demo\\nfunc afterCap( {\\n\");\n", name)
		}
	}
	if len(wantOrder) <= maxSyntaxCheckWarnings {
		t.Fatalf("test setup expected >%d broken files within first 20 eligible, got %d", maxSyntaxCheckWarnings, len(wantOrder))
	}
	wantOrder = wantOrder[:maxSyntaxCheckWarnings]

	res := runCodeExec(ExecRequest{
		Cwd:        dir,
		DiffMode:   "auto",
		AllowShell: &allowShell,
		Code:       js.String(),
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	if len(res.SyntaxWarnings) != maxSyntaxCheckWarnings {
		t.Fatalf("expected %d warnings (capped), got %d: %v", maxSyntaxCheckWarnings, len(res.SyntaxWarnings), res.SyntaxWarnings)
	}
	for i, wantName := range wantOrder {
		if !strings.Contains(res.SyntaxWarnings[i], wantName) {
			t.Fatalf("warning[%d] order mismatch: got %q, want substring %q (all=%v)", i, res.SyntaxWarnings[i], wantName, res.SyntaxWarnings)
		}
		if strings.HasSuffix(wantName, "_unterm.go") && !strings.Contains(res.SyntaxWarnings[i], "String.raw") {
			t.Fatalf("warning[%d] for %s missing String.raw hint: %q", i, wantName, res.SyntaxWarnings[i])
		}
	}

	// 2. Parallel 2 MiB stop-on-exhaustion rule:
	// First 2 broken files (900 KiB each = 1.8 MiB) MUST be reported in order,
	// 3rd broken file (300 KiB -> exceeds 2 MiB) stops selection,
	// so 4th small broken file is NOT checked even though it would fit in the remaining 200 KiB.
	resBudget := runCodeExec(ExecRequest{
		Cwd:        dir,
		DiffMode:   "auto",
		AllowShell: &allowShell,
		Code: `
			const bad900K = "package demo\n// " + "a".repeat(900*1024) + "\nfunc b( {\n";
			const bad300K = "package demo\n// " + "b".repeat(300*1024) + "\nfunc c( {\n";
			fs.write("p_second_900k.go", bad900K);
			fs.write("p_first_900k.go", bad900K);
			fs.write("p_over_300k.go", bad300K);
			fs.write("p_tail_small.go", "package demo\nfunc tail( {\n");
		`,
	})
	if resBudget.Error != "" {
		t.Fatalf("unexpected error: %s", resBudget.Error)
	}
	if len(resBudget.SyntaxWarnings) != 2 {
		t.Fatalf("expected 2 warnings before 2 MiB budget exhaustion, got %d: %v", len(resBudget.SyntaxWarnings), resBudget.SyntaxWarnings)
	}
	if !strings.Contains(resBudget.SyntaxWarnings[0], "p_second_900k.go") ||
		!strings.Contains(resBudget.SyntaxWarnings[1], "p_first_900k.go") {
		t.Fatalf("expected warnings in originalOrder [p_second_900k.go, p_first_900k.go], got %v", resBudget.SyntaxWarnings)
	}
}

func TestBoundedBufferTailRingBufferWrapAndBoundaries(t *testing.T) {
	t.Run("wrap_around_small_writes_and_utf8", func(t *testing.T) {
		b := &boundedBuffer{limit: 2000}
		b.WriteString(strings.Repeat("H", maxCacheBytes))

		var written strings.Builder
		for i := range 120 {
			chunk := fmt.Sprintf("line-%03d-日本語-%02d\n", i, i%10)
			b.WriteString(chunk)
			written.WriteString(chunk)
		}
		sentinel := "END_WRAP_SENTINEL=42\n"
		b.WriteString(sentinel)
		written.WriteString(sentinel)

		if !b.fullOverflow {
			t.Fatalf("expected fullOverflow=true")
		}
		if b.tailLen != maxTailPreserveBytes {
			t.Fatalf("expected tailLen=%d, got %d", maxTailPreserveBytes, b.tailLen)
		}
		if b.tailPos == 0 {
			t.Fatalf("expected non-zero tailPos to exercise wrapped linearization")
		}

		stdout1, truncated, total, _, _, _ := b.Render()
		if !truncated || total != maxCacheBytes+written.Len() {
			t.Fatalf("unexpected metadata: truncated=%v total=%d want=%d", truncated, total, maxCacheBytes+written.Len())
		}
		if len(stdout1) > b.limit {
			t.Fatalf("rendered stdout (%d) exceeded limit %d", len(stdout1), b.limit)
		}
		if !utf8.ValidString(stdout1) {
			t.Fatalf("rendered stdout is not valid UTF-8")
		}

		all := written.String()
		wantTailSource := all[len(all)-maxTailPreserveBytes:]
		wantTail := strings.TrimLeft(snapTailSuffix(wantTailSource, 400), "\n")
		if !strings.HasSuffix(stdout1, wantTail) {
			t.Fatalf("rendered stdout tail mismatch:\ngot suffix: %q\nwant suffix: %q", stdout1[max(0, len(stdout1)-len(wantTail)-20):], wantTail)
		}
		if !strings.Contains(stdout1, "END_WRAP_SENTINEL=42") {
			t.Fatalf("expected sentinel in rendered stdout")
		}

		// Second Render call must be idempotent.
		stdout2, _, _, _, _, _ := b.Render()
		if stdout2 != stdout1 {
			t.Fatalf("expected idempotent Render output")
		}
	})

	t.Run("exact_boundary_writes", func(t *testing.T) {
		// 1. Partial fill (< maxTailPreserveBytes) after overflow.
		b := &boundedBuffer{limit: 2000}
		b.WriteString(strings.Repeat("a", maxCacheBytes))
		partial := "partial-tail-line\nPARTIAL_TAIL_OK\n"
		b.WriteString(partial)
		if b.tailLen != len(partial) || b.tailPos != len(partial) {
			t.Fatalf("expected tailLen=%d tailPos=%d, got tailLen=%d tailPos=%d", len(partial), len(partial), b.tailLen, b.tailPos)
		}
		stdout, truncated, _, _, _, _ := b.Render()
		if !truncated || !strings.Contains(stdout, "PARTIAL_TAIL_OK") {
			t.Fatalf("expected partial tail preserved, got truncated=%v stdout=%q", truncated, stdout)
		}

		// 2. Exact maxTailPreserveBytes write.
		exact := strings.Repeat("E", maxTailPreserveBytes-16) + "EXACT_2048_END!\n"
		b.WriteString(exact)
		if b.tailLen != maxTailPreserveBytes || b.tailPos != 0 {
			t.Fatalf("expected tailLen=%d tailPos=0, got tailLen=%d tailPos=%d", maxTailPreserveBytes, b.tailLen, b.tailPos)
		}
		stdout, _, _, _, _, _ = b.Render()
		if !strings.Contains(stdout, "EXACT_2048_END!") {
			t.Fatalf("expected exact boundary tail preserved")
		}

		// 3. Oversized write (> maxTailPreserveBytes).
		oversized := strings.Repeat("O", maxTailPreserveBytes+500) + "OVERSIZED_END!\n"
		b.WriteString(oversized)
		if b.tailLen != maxTailPreserveBytes || b.tailPos != 0 {
			t.Fatalf("expected tailLen=%d tailPos=0 after oversized write, got tailLen=%d tailPos=%d", maxTailPreserveBytes, b.tailLen, b.tailPos)
		}
		stdout, _, _, _, _, _ = b.Render()
		if !strings.Contains(stdout, "OVERSIZED_END!") {
			t.Fatalf("expected oversized tail preserved")
		}

		// 4. Exact wrap landing back on tailPos == 0 via small writes (32 * 64 = 2048).
		b2 := &boundedBuffer{limit: 2000}
		b2.WriteString(strings.Repeat("x", maxCacheBytes))
		var last string
		for i := range 32 {
			chunk := fmt.Sprintf("%063d\n", i)
			b2.WriteString(chunk)
			last = chunk
		}
		if b2.tailLen != maxTailPreserveBytes || b2.tailPos != 0 {
			t.Fatalf("expected exact wrap tailLen=%d tailPos=0, got tailLen=%d tailPos=%d", maxTailPreserveBytes, b2.tailLen, b2.tailPos)
		}
		stdout, _, _, _, _, _ = b2.Render()
		if !strings.Contains(stdout, strings.TrimSpace(last)) {
			t.Fatalf("expected last wrapped chunk in stdout")
		}
	})

	t.Run("empty_writes_after_overflow", func(t *testing.T) {
		b := &boundedBuffer{limit: 2000}
		b.WriteString(strings.Repeat("x", maxCacheBytes+100))
		b.WriteString("AFTER_OVERFLOW_SENTINEL\n")
		posBefore, lenBefore := b.tailPos, b.tailLen
		outBefore, _, _, _, _, _ := b.Render()

		for range 5 {
			b.WriteString("")
		}
		if b.tailPos != posBefore || b.tailLen != lenBefore {
			t.Fatalf("empty writes mutated ring state: before=(%d,%d) after=(%d,%d)", posBefore, lenBefore, b.tailPos, b.tailLen)
		}
		outAfter, _, _, _, _, _ := b.Render()
		if outAfter != outBefore {
			t.Fatalf("empty writes changed rendered output")
		}
	})
}

func TestBoundedBufferReclaimMarkerSpaceFastPathAndFallback(t *testing.T) {
	t.Run("fast_path_reuses_summary_without_highlights", func(t *testing.T) {
		b := &boundedBuffer{limit: 2000}
		for i := 1; i <= 200; i++ {
			b.WriteString(fmt.Sprintf("  %03d: plain payload line %s\n", i, strings.Repeat("p", 35)))
		}
		stdout, truncated, total, shown, nextOff, fullText := b.Render()
		if !truncated || len(stdout) > b.limit || len(fullText) != total {
			t.Fatalf("unexpected render state: truncated=%v len=%d total=%d full=%d", truncated, len(stdout), total, len(fullText))
		}
		tailLen := shown - nextOff
		wantLines, wantHighlights, _ := summarizeOmittedContent(fullText[nextOff : len(fullText)-tailLen])
		if len(wantHighlights) != 0 {
			t.Fatalf("expected no highlights in plain payload, got %v", wantHighlights)
		}
		wantMarker := fmt.Sprintf("... [%d bytes omitted (%d lines)] ...", total-shown, wantLines)
		if !strings.Contains(stdout, wantMarker) {
			t.Fatalf("expected marker %q in stdout:\n%s", wantMarker, stdout)
		}
	})

	t.Run("fast_path_reuses_summary_with_later_highlight", func(t *testing.T) {
		b := &boundedBuffer{limit: 2000}
		for i := 1; i <= 45; i++ {
			b.WriteString(fmt.Sprintf("  %03d: plain head line %s\n", i, strings.Repeat("h", 30)))
		}
		b.WriteString("=== later_section.go ===\n")
		for i := 1; i <= 60; i++ {
			b.WriteString(fmt.Sprintf("  %03d: plain tail line %s\n", i, strings.Repeat("t", 30)))
		}
		stdout, truncated, _, shown, nextOff, fullText := b.Render()
		if !truncated || len(stdout) > b.limit {
			t.Fatalf("unexpected render state: truncated=%v len=%d", truncated, len(stdout))
		}
		tailLen := shown - nextOff
		wantLines, _, _ := summarizeOmittedContent(fullText[nextOff : len(fullText)-tailLen])
		wantLineNote := fmt.Sprintf("(%d lines) | missed: === later_section.go ===", wantLines)
		if !strings.Contains(stdout, wantLineNote) {
			t.Fatalf("expected %q in stdout:\n%s", wantLineNote, stdout)
		}
	})

	t.Run("fallback_when_highlight_moves_into_reclaimed_head", func(t *testing.T) {
		// limit=2000 => tailBudget=400, maxMarkerBytes=320, headBudget=1278.
		// Place a highlight right after byte 1278 so it starts inside omittedSlice on pass 1,
		// then gets pulled into biggerHead when unused marker space (~230 bytes) is reclaimed.
		b := &boundedBuffer{limit: 2000}
		for b.TotalBytes() < 1260 {
			b.WriteString("01234567890123456789012345678\n") // 30 bytes each -> 42 lines = 1260 bytes
		}
		b.WriteString("=== reclaimed_section.go ===\n")
		for i := 1; i <= 30; i++ {
			b.WriteString(fmt.Sprintf("  %03d: middle line %s\n", i, strings.Repeat("m", 35)))
		}
		b.WriteString("=== still_omitted.go ===\n")
		for i := 1; i <= 30; i++ {
			b.WriteString(fmt.Sprintf("  %03d: trailing line %s\n", i, strings.Repeat("z", 35)))
		}

		stdout, truncated, _, _, _, _ := b.Render()
		if !truncated || len(stdout) > b.limit {
			t.Fatalf("unexpected render state: truncated=%v len=%d", truncated, len(stdout))
		}
		markerIdx := strings.Index(stdout, "... [")
		if markerIdx < 0 {
			t.Fatalf("expected omission marker in stdout:\n%s", stdout)
		}
		headPart := stdout[:markerIdx]
		markerLine := stdout[markerIdx:]
		if nl := strings.IndexByte(markerLine, '\n'); nl >= 0 {
			markerLine = markerLine[:nl]
		}
		if !strings.Contains(headPart, "=== reclaimed_section.go ===") {
			t.Fatalf("expected reclaimed section to move into head, got head:\n%s", headPart)
		}
		if strings.Contains(markerLine, "=== reclaimed_section.go ===") {
			t.Fatalf("reclaimed section should not remain in missed marker: %s", markerLine)
		}
		if !strings.Contains(markerLine, "=== still_omitted.go ===") {
			t.Fatalf("expected remaining omitted section in missed marker: %s", markerLine)
		}
	})

	t.Run("fallback_when_reclaimed_splits_line_mid_line", func(t *testing.T) {
		// Create a long line without newlines spanning the biggerHead boundary so reclaimed
		// does not end with '\n', forcing a fresh summarizeOmittedContent pass.
		b := &boundedBuffer{limit: 2000}
		for b.TotalBytes() < 1260 {
			b.WriteString("01234567890123456789012345678\n") // 1260 bytes
		}
		// 500-byte line without newline: biggerHead will cut mid-line inside this block.
		b.WriteString(strings.Repeat("x", 240) + "func splitReveal() {\n")
		for i := 1; i <= 40; i++ {
			b.WriteString(fmt.Sprintf("  %03d: body line %s\n", i, strings.Repeat("b", 35)))
		}

		stdout, truncated, total, shown, nextOff, fullText := b.Render()
		if !truncated || len(stdout) > b.limit {
			t.Fatalf("unexpected render state: truncated=%v len=%d", truncated, len(stdout))
		}
		tailLen := shown - nextOff
		wantLines, wantHighlights, _ := summarizeOmittedContent(fullText[nextOff : len(fullText)-tailLen])
		wantMarker := formatOmittedMarker(total-shown, wantLines, wantHighlights, min(320, b.limit-shown-2))
		if !strings.Contains(stdout, wantMarker) {
			t.Fatalf("expected fallback marker %q in stdout:\n%s", wantMarker, stdout)
		}
	})
}

func BenchmarkBoundedBufferOverflowWrites(b *testing.B) {
	const numWrites = 50000
	prefix := strings.Repeat("a", maxCacheBytes+1)
	chunk := "0123456789abcdef0123456789abcde\n" // 32 bytes

	b.ReportAllocs()
	for range b.N {
		b.StopTimer()
		buf := &boundedBuffer{limit: defaultMaxOutByte}
		buf.WriteString(prefix)
		b.StartTimer()
		for range numWrites {
			buf.WriteString(chunk)
		}
	}
}

func BenchmarkBoundedBufferRender400KB(b *testing.B) {
	buf := &boundedBuffer{limit: defaultMaxOutByte}
	line := "  123: var payload = \"abcdefghijklmnopqrstuvwxyz0123456789\"\n"
	for buf.TotalBytes() < 400*1024 {
		buf.WriteString(line)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		stdout, truncated, _, _, _, _ := buf.Render()
		if !truncated || len(stdout) == 0 {
			b.Fatalf("expected truncated non-empty output")
		}
	}
}

func TestBoundedBufferRender_ReclaimPastMaxScanBytes(t *testing.T) {
	plainLine := strings.Repeat("p", 63) + "\n" // 64 bytes
	var probe strings.Builder
	for probe.Len() < 2000 {
		probe.WriteString(plainLine)
	}
	headBytes := len(snapHeadPrefix(probe.String(), 2000-2000/3-280))
	var src strings.Builder
	for src.Len() < headBytes+omittedMaxScanBytes+64 {
		src.WriteString(plainLine)
	}
	src.WriteString("=== late_section.go ===\n")
	src.WriteString(strings.Repeat(plainLine, 40))
	target := &boundedBuffer{limit: 2000}
	target.WriteString(src.String())
	fullStr := target.full.String()
	origHead := snapHeadPrefix(fullStr, 2000-2000/3-280)
	origTail := snapTailSuffix(fullStr, 2000/3)
	origOmitted := fullStr[len(origHead) : len(fullStr)-len(origTail)]
	if len(origOmitted) <= omittedMaxScanBytes {
		t.Fatalf("expected origOmitted > omittedMaxScanBytes, got %d", len(origOmitted))
	}
	_, _, first := summarizeOmittedContent(origOmitted)
	marker0 := formatOmittedMarker(len(origOmitted), strings.Count(origOmitted, "\n"), nil, 280)
	extra := 280 - len(marker0)
	biggerHead := snapHeadPrefix(fullStr, 2000-2000/3-280+extra)
	newOmitted := fullStr[len(biggerHead) : len(fullStr)-len(origTail)]
	_, wantHighlights, _ := summarizeOmittedContent(newOmitted)
	if first != -1 || len(wantHighlights) == 0 {
		t.Fatalf("fixture setup missed boundary: first=%d wantHighlights=%v", first, wantHighlights)
	}
	out, truncated, _, _, _, _ := target.Render()
	if !truncated || !strings.Contains(out, "late_section.go") {
		t.Fatalf("expected reclaimed highlight late_section.go in output, got:\n%s", out)
	}
}

func TestCheckGoFileSyntaxDiffScopedParity(t *testing.T) {
	// Build a realistic multi-declaration Go file large enough that single-decl
	// edits stay well below the 50% size threshold.
	var baseBuilder strings.Builder
	baseBuilder.WriteString("// header comment A\n")
	baseBuilder.WriteString("package demo\n\n")
	baseBuilder.WriteString("import (\n\t\"fmt\"\n\t\"strings\"\n)\n\n")
	baseBuilder.WriteString("const (\n\tAlpha = iota\n\tBeta\n\tGamma\n)\n\n")
	baseBuilder.WriteString("type Sample struct {\n\tName string\n\tVal  int\n}\n\n")
	baseBuilder.WriteString("var globalVal = 42\n\n")
	baseBuilder.WriteString("// doc comment for targetFunc\n")
	baseBuilder.WriteString("func targetFunc(s Sample) string {\n\treturn fmt.Sprintf(\"%s:%d\", strings.TrimSpace(s.Name), s.Val)\n}\n\n")
	for i := range 25 {
		fmt.Fprintf(&baseBuilder, "func filler%02d(x int) int {\n\tacc := x + %d\n\tfor j := 0; j < 4; j++ {\n\t\tacc += j * %d\n\t}\n\treturn acc\n}\n\n", i, i+1, i+2)
	}
	base := baseBuilder.String()

	tests := []struct {
		name        string
		orig        string
		origExisted bool
		edited      string
		wantMode    goSyntaxCheckMode
		wantWarnSub string
	}{
		{
			name:        "comment_before_package",
			orig:        base,
			origExisted: true,
			edited:      strings.Replace(base, "// header comment A", "// header comment B", 1),
			wantMode:    goSyntaxSkipped,
		},
		{
			name:        "doc_comment_between_decls",
			orig:        base,
			origExisted: true,
			edited:      strings.Replace(base, "// doc comment for targetFunc", "// updated doc comment for targetFunc", 1),
			wantMode:    goSyntaxSkipped,
		},
		{
			name:        "single_function_valid_edit",
			orig:        base,
			origExisted: true,
			edited:      strings.Replace(base, "strings.TrimSpace(s.Name)", "strings.ToUpper(s.Name)", 1),
			wantMode:    goSyntaxScoped,
		},
		{
			name:        "single_function_balanced_syntax_error",
			orig:        base,
			origExisted: true,
			edited:      strings.Replace(base, "return fmt.Sprintf", "return == fmt.Sprintf", 1),
			wantMode:    goSyntaxFull,
			wantWarnSub: "demo.go:",
		},
		{
			name:        "single_function_unterminated_string_with_hint",
			orig:        base,
			origExisted: true,
			edited:      strings.Replace(base, "\"%s:%d\"", "\"%s:\n%d\"", 1),
			wantMode:    goSyntaxFull,
			wantWarnSub: "String.raw",
		},
		{
			name:        "single_function_unbalanced_braces",
			orig:        base,
			origExisted: true,
			edited:      strings.Replace(base, "func targetFunc(s Sample) string {", "func targetFunc(s Sample) string {{", 1),
			wantMode:    goSyntaxFull,
			wantWarnSub: "demo.go:",
		},
		{
			name:        "multi_declaration_valid_edit",
			orig:        base,
			origExisted: true,
			edited: strings.Replace(
				strings.Replace(base, "var globalVal = 42", "var globalVal = 99", 1),
				"strings.TrimSpace(s.Name)", "strings.ToLower(s.Name)", 1,
			),
			wantMode: goSyntaxScoped,
		},
		{
			name:        "grouped_const_iota_valid_edit",
			orig:        base,
			origExisted: true,
			edited:      strings.Replace(base, "\tGamma\n", "\tGamma\n\tDelta\n", 1),
			wantMode:    goSyntaxScoped,
		},
		{
			name:        "grouped_const_invalid_edit",
			orig:        base,
			origExisted: true,
			edited:      strings.Replace(base, "\tBeta\n", "\tBeta = == 1\n", 1),
			wantMode:    goSyntaxFull,
			wantWarnSub: "demo.go:",
		},
		{
			name:        "package_clause_edit_falls_back",
			orig:        base,
			origExisted: true,
			edited:      strings.Replace(base, "package demo", "package demo2", 1),
			wantMode:    goSyntaxFull,
		},
		{
			name:        "import_edit_falls_back",
			orig:        base,
			origExisted: true,
			edited:      strings.Replace(base, "\"strings\"", "\"strconv\"", 1),
			wantMode:    goSyntaxFull,
		},
		{
			name:        "new_file_falls_back",
			orig:        "",
			origExisted: false,
			edited:      base,
			wantMode:    goSyntaxFull,
		},
		{
			name:        "line_directive_comment_falls_back",
			orig:        base,
			origExisted: true,
			edited:      strings.Replace(base, "// header comment A", "//line fake.go:100", 1),
			wantMode:    goSyntaxFull,
		},
		{
			name:        "block_line_directive_falls_back",
			orig:        base,
			origExisted: true,
			edited:      strings.Replace(base, "// header comment A", "/*line fake.go:100*/", 1),
			wantMode:    goSyntaxFull,
		},
		{
			name:        "unclosed_block_comment_falls_back",
			orig:        base,
			origExisted: true,
			edited:      strings.Replace(base, "// header comment A", "/* unclosed comment", 1),
			wantMode:    goSyntaxFull,
			wantWarnSub: "demo.go:",
		},
		{
			name:        "pure_deletion_merging_two_funcs_on_one_line",
			orig:        base,
			origExisted: true,
			edited:      strings.Replace(base, "}\n\nfunc filler00", "} func filler00", 1),
			wantMode:    goSyntaxFull,
			wantWarnSub: "demo.go:",
		},
		{
			name:        "broad_refactor_exceeds_threshold",
			orig:        base,
			origExisted: true,
			edited:      strings.ReplaceAll(base, "acc", "sum"),
			wantMode:    goSyntaxFull,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotWarn, gotMode := checkGoFileSyntaxDiffScoped("demo.go", []byte(tc.orig), tc.origExisted, []byte(tc.edited))
			wantWarn := checkGoFileSyntaxFull("demo.go", []byte(tc.edited))
			if gotWarn != wantWarn {
				t.Fatalf("warning mismatch vs full parser.ParseFile:\n  got:  %q\n  want: %q", gotWarn, wantWarn)
			}
			if gotMode != tc.wantMode {
				t.Fatalf("mode mismatch: got %d, want %d", gotMode, tc.wantMode)
			}
			if tc.wantWarnSub != "" && !strings.Contains(gotWarn, tc.wantWarnSub) {
				t.Fatalf("expected warning containing %q, got %q", tc.wantWarnSub, gotWarn)
			}
		})
	}
}

func TestCheckGoFileSyntaxDiffScopedSkipsUntouchedDecls(t *testing.T) {
	// Construct a large Go file where an untouched function body has a balanced
	// syntax error (documenting the known boundary) while the edit only touches
	// either a top-level comment or a separate valid function. If untouched
	// declarations were AST-parsed, parser.ParseFile would fail on brokenUntouched.
	var sb strings.Builder
	sb.WriteString("// MARKER_A\npackage demo\n\n")
	sb.WriteString("func editedValid(x int) int {\n\treturn x + 1\n}\n\n")
	sb.WriteString("func brokenUntouched() {\n\tif == 1 {}\n}\n\n")
	for i := range 30 {
		fmt.Fprintf(&sb, "func pad%02d(v int) int {\n\treturn v * %d\n}\n\n", i, i+3)
	}
	orig := sb.String()

	// 1. Comment edit skips AST parsing entirely.
	commentEdited := strings.Replace(orig, "// MARKER_A", "// MARKER_B", 1)
	if warn, mode := checkGoFileSyntaxDiffScoped("large.go", []byte(orig), true, []byte(commentEdited)); warn != "" || mode != goSyntaxSkipped {
		t.Fatalf("expected comment edit to skip AST parsing (mode=%d, warn=%q)", mode, warn)
	}

	// 2. Localized edit to editedValid parses only editedValid, not brokenUntouched.
	funcEdited := strings.Replace(orig, "return x + 1", "return x + 2", 1)
	if warn, mode := checkGoFileSyntaxDiffScoped("large.go", []byte(orig), true, []byte(funcEdited)); warn != "" || mode != goSyntaxScoped {
		t.Fatalf("expected localized func edit to stay scoped (mode=%d, warn=%q)", mode, warn)
	}

	// 3. Editing brokenUntouched itself MUST detect the syntax error and match full parse.
	brokenEdited := strings.Replace(orig, "if == 1 {}", "if == 2 {}", 1)
	gotWarn, gotMode := checkGoFileSyntaxDiffScoped("large.go", []byte(orig), true, []byte(brokenEdited))
	wantWarn := checkGoFileSyntaxFull("large.go", []byte(brokenEdited))
	if gotMode != goSyntaxFull || gotWarn == "" || gotWarn != wantWarn {
		t.Fatalf("expected edit to brokenUntouched to fall back and match full parse: mode=%d got=%q want=%q", gotMode, gotWarn, wantWarn)
	}
}

func TestCodeExecDiffScopedGoSyntaxIntegration(t *testing.T) {
	dir := t.TempDir()
	allowShell := false

	var sb strings.Builder
	sb.WriteString("// header v1\npackage demo\n\n")
	sb.WriteString("func greet(name string) string {\n\treturn \"hi \" + name\n}\n\n")
	for i := range 20 {
		fmt.Fprintf(&sb, "func helper%02d(n int) int {\n\treturn n + %d\n}\n\n", i, i)
	}
	origSrc := sb.String()

	// Create initial valid file.
	resInit := runCodeExec(ExecRequest{
		Cwd:        dir,
		DiffMode:   "auto",
		AllowShell: &allowShell,
		Code:       fmt.Sprintf("fs.write(\"app.go\", %q);", origSrc),
	})
	if resInit.Error != "" || len(resInit.SyntaxWarnings) != 0 {
		t.Fatalf("initial write failed: err=%q warnings=%v", resInit.Error, resInit.SyntaxWarnings)
	}

	// 1. Valid localized edit produces 0 syntax warnings.
	resValidEdit := runCodeExec(ExecRequest{
		Cwd:        dir,
		DiffMode:   "auto",
		AllowShell: &allowShell,
		Code:       `fs.edit("app.go", 'return "hi " + name', 'return "hello " + name');`,
	})
	if resValidEdit.Error != "" || len(resValidEdit.SyntaxWarnings) != 0 {
		t.Fatalf("valid localized edit failed: err=%q warnings=%v", resValidEdit.Error, resValidEdit.SyntaxWarnings)
	}

	// 2. Invalid localized edit (unterminated string) reports exact warning + String.raw hint.
	resBadEdit := runCodeExec(ExecRequest{
		Cwd:        dir,
		DiffMode:   "auto",
		AllowShell: &allowShell,
		Code:       "fs.edit(\"app.go\", 'return \"hello \" + name', 'return \"hello \\n\" + name');",
	})
	if resBadEdit.Error != "" {
		t.Fatalf("expected non-blocking syntax warning, got hard error: %s", resBadEdit.Error)
	}
	if len(resBadEdit.SyntaxWarnings) != 1 {
		t.Fatalf("expected 1 syntax warning, got %v", resBadEdit.SyntaxWarnings)
	}
	wantFull := checkGoFileSyntaxFull("app.go", []byte(strings.Replace(origSrc, "return \"hi \" + name", "return \"hello \n\" + name", 1)))
	if resBadEdit.SyntaxWarnings[0] != wantFull {
		t.Fatalf("end-to-end SyntaxWarnings mismatch:\n  got:  %q\n  want: %q", resBadEdit.SyntaxWarnings[0], wantFull)
	}
}