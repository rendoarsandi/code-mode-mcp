package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

func marshalCompactNoEscape(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprintf("%v", v)
	}
	return strings.TrimRight(buf.String(), "\n")
}

func formatOutputContinuationHint(res ExecResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "code_read({ outputId: %q, outputOffset: %d", res.OutputId, res.NextOffset)
	if res.SessionId != "" && res.SessionId != getServerDefaultSession() {
		fmt.Fprintf(&b, ", sessionId: %q", res.SessionId)
	}
	if res.resolvedCwd != "" {
		defaultReadCwd := strings.TrimSpace(getServerReadDefaultCwd())
		if defaultReadCwd == "" {
			defaultReadCwd = strings.TrimSpace(getConfiguredRoot())
		}
		if defaultReadCwd == "" {
			if wd, err := os.Getwd(); err == nil {
				defaultReadCwd = wd
			}
		}
		if canon, err := resolveCanonicalDir(defaultReadCwd); err != nil || canon != res.resolvedCwd {
			fmt.Fprintf(&b, ", cwd: %q", res.resolvedCwd)
		}
	}
	b.WriteString(" })")
	return b.String()
}

// formatExecResult renders ExecResult as compact plain text without JSON-escaping stdout/diffs.
func formatExecResult(res ExecResult) string {
	var b strings.Builder
	if res.Stdout != "" {
		b.WriteString(strings.TrimRight(res.Stdout, "\n"))
		b.WriteByte('\n')
	}
	writeExecTruncationNotice(&b, res)
	writeExecInlineResult(&b, res)
	writeExecDiagnostics(&b, res)
	writeExecError(&b, res)
	writeExecMeta(&b, res)
	return b.String()
}

func writeExecTruncationNotice(b *strings.Builder, res ExecResult) {
	if !res.Truncated {
		return
	}
	shown := res.ShownBytes
	if shown <= 0 {
		shown = len(res.Stdout)
	}
	dropped := max(res.TotalBytes-shown, 0)
	clampNote := ""
	if res.maxOutClamped {
		clampNote = fmt.Sprintf(" | maxOutputBytes capped at %d", maxOutByteLimit)
	}
	if res.OutputId != "" && res.NextOffset > 0 {
		fmt.Fprintf(b, "[truncated: showed %d/%d bytes (%d dropped)%s | outputId=%s nextOffset=%d — call %s to continue; next time split >8KB full reads into parallel code_read calls in one turn]\n",
			shown, res.TotalBytes, dropped, clampNote, res.OutputId, res.NextOffset, formatOutputContinuationHint(res))
	} else if res.OutputId != "" {
		fmt.Fprintf(b, "[truncated: showed %d/%d bytes (%d dropped) | outputId=%s — call %s to read more, or use fs.readSmart / fs.symbols / fs.readFn / fs.readLines(path, start, end)]\n",
			shown, res.TotalBytes, dropped, res.OutputId, formatOutputContinuationHint(res))
	} else {
		fmt.Fprintf(b, "[truncated: showed %d/%d bytes (%d dropped) — narrow output, or use fs.readSmart / fs.symbols / fs.readFn / fs.readLines(path, start, end)]\n",
			shown, res.TotalBytes, dropped)
	}
}

func writeExecInlineResult(b *strings.Builder, res ExecResult) {
	if res.Result == nil {
		return
	}
	if res.Truncated {
		b.WriteString("[result omitted: stdout truncated]\n")
		return
	}
	maxInline := res.maxOut
	if maxInline <= 0 {
		maxInline = defaultMaxOutByte
	}
	const (
		metaReserve   = 16  // "=> " + "\n" + "[1234ms]"
		truncOverhead = 144 // "=> " + "\n" + "[result truncated: ...]\n" + "[1234ms]"
	)
	remain := maxInline - b.Len()
	if remain <= metaReserve && len(res.Stdout) > 0 {
		b.WriteString("[result omitted: stdout filled inline budget]\n")
		return
	}
	var rendered string
	if s, ok := res.Result.(string); ok {
		rendered = s
	} else {
		rendered = marshalCompactNoEscape(res.Result)
	}
	if len(rendered) <= remain-metaReserve {
		b.WriteString("=> ")
		b.WriteString(rendered)
		b.WriteByte('\n')
		return
	}
	truncBudget := remain - truncOverhead
	if truncBudget < 32 && len(res.Stdout) > 0 {
		b.WriteString("[result omitted: stdout filled inline budget]\n")
		return
	}
	if truncBudget < 16 {
		truncBudget = 16
	}
	origLen := len(rendered)
	rendered = trimUTF8Prefix(rendered, truncBudget)
	b.WriteString("=> ")
	b.WriteString(rendered)
	b.WriteByte('\n')
	fmt.Fprintf(b, "[result truncated: showed %d/%d bytes — print filtered fields or increase maxOutputBytes]\n", len(rendered), origLen)
}

func writeExecDiagnostics(b *strings.Builder, res ExecResult) {
	if len(res.Diffs) > 0 {
		b.WriteString("--- diffs ---\n")
		for _, d := range res.Diffs {
			b.WriteString(strings.TrimRight(d, "\n"))
			b.WriteByte('\n')
		}
	}
	if len(res.SyntaxWarnings) > 0 {
		fmt.Fprintf(b, "[SYNTAX WARNINGS (%d) — fix before running tests:]\n", len(res.SyntaxWarnings))
		for _, sw := range res.SyntaxWarnings {
			b.WriteString("  - ")
			b.WriteString(sw)
			b.WriteByte('\n')
		}
	}
	if len(res.FailedChecks) > 0 {
		fmt.Fprintf(b, "[FAILED CHECKS (%d) — do NOT ignore:]\n", len(res.FailedChecks))
		for _, fc := range res.FailedChecks {
			b.WriteString("  - ")
			b.WriteString(fc)
			b.WriteByte('\n')
		}
	}
	if len(res.RunningJobs) > 0 {
		parts := make([]string, 0, len(res.RunningJobs))
		for _, j := range res.RunningJobs {
			parts = append(parts, fmt.Sprintf("#%d %q (%dms)", j.ID, j.Cmd, j.ElapsedMs))
		}
		fmt.Fprintf(b, "[running jobs: %s]\n", strings.Join(parts, ", "))
	}
}

func writeExecError(b *strings.Builder, res ExecResult) {
	if res.Error == "" {
		return
	}
	if len(res.CompletedBeforeError) > 0 {
		steps := res.CompletedBeforeError
		const maxShown = 8
		var summary string
		if len(steps) > maxShown {
			summary = strings.Join(steps[:maxShown], ", ") + fmt.Sprintf(" (+%d more)", len(steps)-maxShown)
		} else {
			summary = strings.Join(steps, ", ")
		}
		if res.RolledBack {
			fmt.Fprintf(b, "[rolled back before error (no files changed): %s]\n", summary)
		} else {
			fmt.Fprintf(b, "[completed before error: %s]\n", summary)
		}
	}
	b.WriteString("--- error ---\n")
	b.WriteString(strings.TrimRight(res.Error, "\n"))
	b.WriteByte('\n')
	if strings.Contains(res.Error, "Object has no member 'list'") {
		b.WriteString("[hint: use fs.glob(pattern, { ignore? }) to list files]\n")
	}
}

func writeExecMeta(b *strings.Builder, res ExecResult) {
	meta := []string{fmt.Sprintf("%dms", res.DurationMs)}
	if res.SessionId != "" {
		meta = append(meta, "session="+res.SessionId)
	}
	if res.DryRun {
		meta = append(meta, "dryRun=true")
	}
	if res.RolledBack {
		meta = append(meta, "rolledBack=true")
	}
	if len(res.EditedFiles) > 0 {
		meta = append(meta, "edited="+strings.Join(res.EditedFiles, ","))
	}
	b.WriteByte('[')
	b.WriteString(strings.Join(meta, " | "))
	b.WriteByte(']')
}
