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

const (
	inlineMetaReserve   = 16  // "=> " + "\n" + "[1234ms]"
	inlineTruncOverhead = 144 // "=> " + "\n" + "[result truncated: ...]\n" + "[1234ms]"
)

func renderInlineResult(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return marshalCompactNoEscape(v)
}

func compactPrettyJSONString(s string) (string, bool) {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < 2 || !strings.ContainsRune(trimmed, '\n') {
		return s, false
	}
	first, last := trimmed[0], trimmed[len(trimmed)-1]
	if !((first == '{' && last == '}') || (first == '[' && last == ']')) {
		return s, false
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(trimmed)); err != nil {
		return s, false
	}
	if buf.Len() >= len(s) {
		return s, false
	}
	return buf.String(), true
}

func renderInlineResultForBudget(v any, budget int) string {
	s := renderInlineResult(v)
	if len(s) <= budget {
		return s
	}
	if compacted, ok := compactPrettyJSONString(s); ok {
		return compacted
	}
	return s
}

func cacheTruncatedInlineResult(res *ExecResult, sessionID, root string) {
	if res.Truncated || res.Result == nil {
		return
	}
	maxInline := res.maxOut
	if maxInline <= 0 {
		maxInline = defaultMaxOutByte
	}
	used := 0
	if res.Stdout != "" {
		used = len(strings.TrimRight(res.Stdout, "\n")) + 1
	}
	remain := maxInline - used
	rendered := renderInlineResultForBudget(res.Result, remain-inlineMetaReserve)
	if len(rendered) <= remain-inlineMetaReserve {
		return
	}
	res.resultOutputId = globalOutputCache.put(rendered, sessionID, root)
}

func formatResultTruncationFooter(res ExecResult, shown, origLen int) string {
	if res.resultOutputId == "" {
		return fmt.Sprintf("[result truncated: showed %d/%d bytes — print filtered fields]\n", shown, origLen)
	}
	dropped := max(origLen-shown, 0)
	hintRes := res
	hintRes.OutputId = res.resultOutputId
	hintRes.NextOffset = shown
	return fmt.Sprintf("[result truncated: showed %d/%d bytes (%d dropped) | outputId=%s nextOffset=%d — call %s to continue, or print filtered fields]\n",
		shown, origLen, dropped, res.resultOutputId, shown, formatOutputContinuationHint(hintRes))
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
	remain := maxInline - b.Len()
	if remain <= inlineMetaReserve && len(res.Stdout) > 0 {
		b.WriteString("[result omitted: stdout filled inline budget]\n")
		return
	}
	rendered := renderInlineResultForBudget(res.Result, remain-inlineMetaReserve)
	if len(rendered) <= remain-inlineMetaReserve {
		b.WriteString("=> ")
		b.WriteString(rendered)
		b.WriteByte('\n')
		return
	}
	origLen := len(rendered)
	overhead := inlineTruncOverhead
	if res.resultOutputId != "" {
		maxFooter := formatResultTruncationFooter(res, origLen, origLen)
		overhead = len(maxFooter) + inlineMetaReserve
	}
	truncBudget := remain - overhead
	if truncBudget < 32 && len(res.Stdout) > 0 {
		b.WriteString("[result omitted: stdout filled inline budget]\n")
		return
	}
	if truncBudget < 16 {
		truncBudget = 16
	}
	rendered = trimUTF8Prefix(rendered, truncBudget)
	b.WriteString("=> ")
	b.WriteString(rendered)
	b.WriteByte('\n')
	b.WriteString(formatResultTruncationFooter(res, len(rendered), origLen))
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
