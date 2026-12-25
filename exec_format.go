package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unsafe"
)

func appendQuoted(b *strings.Builder, s string) {
	var stack [128]byte
	b.Write(strconv.AppendQuote(stack[:0], s))
}

func appendInt(b *strings.Builder, n int64) {
	var stack [24]byte
	b.Write(strconv.AppendInt(stack[:0], n, 10))
}

func decimalLen(n int) int {
	if n < 0 {
		return 1 + decimalLen(-n)
	}
	d := 1
	for n >= 10 {
		n /= 10
		d++
	}
	return d
}

func marshalCompactNoEscape(v any) string {
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprintf("[unserializable %T]", v)
	}
	return strings.TrimRight(sb.String(), "\n")
}

func formatOutputContinuationHintSuffix(res ExecResult) string {
	var b strings.Builder
	if res.SessionId != "" && res.SessionId != getServerDefaultSession() {
		b.WriteString(", sessionId: ")
		appendQuoted(&b, res.SessionId)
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
			b.WriteString(", cwd: ")
			appendQuoted(&b, res.resolvedCwd)
		}
	}
	b.WriteString(" })")
	return b.String()
}

func formatOutputContinuationHintWithSuffix(outputID string, nextOffset int, suffix string) string {
	return fmt.Sprintf("code_read({ outputId: %q, outputOffset: %d%s", outputID, nextOffset, suffix)
}

func formatOutputContinuationHint(res ExecResult) string {
	return formatOutputContinuationHintWithSuffix(res.OutputId, res.NextOffset, formatOutputContinuationHintSuffix(res))
}

const (
	maxEditedFooterPaths = 8
	maxEditedFooterBytes = 256
)

func truncatedStdoutFooterReserve(maxOutClamped bool, sessionID, resolvedCwd string, hasResult, dryRun, editedNoDiff bool) int {
	// Base covers: "\n" after stdout (1) + truncation notice static text/numbers/outputId/base hint (~317) + meta "[999999ms]" (10).
	reserve := 328
	if maxOutClamped {
		reserve += 36 // " | maxOutputBytes capped at 10000"
	}
	if hasResult {
		reserve += 35 // "[result omitted: stdout truncated]\n"
	}
	if sessionID != "" {
		// Account for Go %q escaping of backslashes/quotes/control chars in hint + " | session=%s".
		reserve += len(sessionID)*4 + 28
	}
	if resolvedCwd != "" {
		// Account for Go %q escaping of backslashes/quotes/control chars in ", cwd: %q".
		reserve += len(resolvedCwd)*2 + 18
	}
	if dryRun {
		reserve += 14 // " | dryRun=true"
	}
	if editedNoDiff {
		// Cover bounded path list (up to maxEditedFooterBytes) plus " | edited=" and " (+N more)".
		reserve += maxEditedFooterBytes + 24
	}
	reserve += 48 // slack for meta suffixes such as " | rolledBack=true" and short " | edited=..."
	return reserve
}

// formatExecResult renders ExecResult as compact plain text without JSON-escaping stdout/diffs.
func formatExecResult(res ExecResult) string {
	var b strings.Builder
	est := len(res.Stdout) + 64
	if res.hasRenderedResult {
		est += len(res.renderedResult)
	}
	b.Grow(min(est, maxOutByteLimit))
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
	if len(trimmed) < 2 {
		return s, false
	}
	first, last := trimmed[0], trimmed[len(trimmed)-1]
	if !((first == '{' && last == '}') || (first == '[' && last == ']')) {
		return s, false
	}
	if strings.IndexByte(trimmed, '\n') < 0 {
		return s, false
	}
	var buf bytes.Buffer
	buf.Grow(len(trimmed))
	src := unsafe.Slice(unsafe.StringData(trimmed), len(trimmed))
	if err := json.Compact(&buf, src); err != nil {
		return s, false
	}
	if buf.Len() >= len(s) {
		return s, false
	}
	out := buf.Bytes()
	return unsafe.String(unsafe.SliceData(out), len(out)), true
}

var renderInlineResultHook func()

func renderInlineResultForBudget(v any, budget int) string {
	if renderInlineResultHook != nil {
		renderInlineResultHook()
	}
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
	res.renderedResult = rendered
	res.hasRenderedResult = true
	if len(rendered) <= remain-inlineMetaReserve {
		return
	}
	res.resultOutputId = globalOutputCache.put(rendered, sessionID, root)
}

func resultTruncationFooterMaxLen(outputID string, origLen int, hintSuffix string) int {
	// Matches writeResultTruncationFooter with shown=origLen, dropped=0.
	const staticLen = len("[result truncated: showed ") +
		len("/") +
		len(" bytes (") +
		len(" dropped) | outputId=") +
		len(" nextOffset=") +
		len(" — call code_read({ outputId: ") +
		len(", outputOffset: ") +
		len(" to continue, or print filtered fields]\n")
	var qbuf [128]byte
	quotedIDLen := len(strconv.AppendQuote(qbuf[:0], outputID))
	origDigits := decimalLen(origLen)
	return staticLen + origDigits*5 + len(outputID) + quotedIDLen + len(hintSuffix)
}

func writeResultTruncationFooter(b *strings.Builder, outputID string, shown, origLen int, hintSuffix string) {
	if outputID == "" {
		b.WriteString("[result truncated: showed ")
		appendInt(b, int64(shown))
		b.WriteByte('/')
		appendInt(b, int64(origLen))
		b.WriteString(" bytes — print filtered fields]\n")
		return
	}
	dropped := max(origLen-shown, 0)
	b.WriteString("[result truncated: showed ")
	appendInt(b, int64(shown))
	b.WriteByte('/')
	appendInt(b, int64(origLen))
	b.WriteString(" bytes (")
	appendInt(b, int64(dropped))
	b.WriteString(" dropped) | outputId=")
	b.WriteString(outputID)
	b.WriteString(" nextOffset=")
	appendInt(b, int64(shown))
	b.WriteString(" — call code_read({ outputId: ")
	appendQuoted(b, outputID)
	b.WriteString(", outputOffset: ")
	appendInt(b, int64(shown))
	b.WriteString(hintSuffix)
	b.WriteString(" to continue, or print filtered fields]\n")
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
	var rendered string
	if res.hasRenderedResult {
		rendered = res.renderedResult
	} else {
		rendered = renderInlineResultForBudget(res.Result, remain-inlineMetaReserve)
	}
	if len(rendered) <= remain-inlineMetaReserve {
		b.WriteString("=> ")
		b.WriteString(rendered)
		b.WriteByte('\n')
		return
	}
	origLen := len(rendered)
	overhead := inlineTruncOverhead
	hintSuffix := ""
	if res.resultOutputId != "" {
		hintSuffix = formatOutputContinuationHintSuffix(res)
		overhead = resultTruncationFooterMaxLen(res.resultOutputId, origLen, hintSuffix) + inlineMetaReserve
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
	writeResultTruncationFooter(b, res.resultOutputId, len(rendered), origLen, hintSuffix)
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

func writeEditedFileCount(b *strings.Builder, n int) {
	appendInt(b, int64(n))
	if n == 1 {
		b.WriteString(" file")
	} else {
		b.WriteString(" files")
	}
}

func writeExecMeta(b *strings.Builder, res ExecResult) {
	b.WriteByte('[')
	appendInt(b, res.DurationMs)
	b.WriteString("ms")
	if res.SessionId != "" {
		b.WriteString(" | session=")
		b.WriteString(res.SessionId)
	}
	if res.DryRun {
		b.WriteString(" | dryRun=true")
	}
	if res.RolledBack {
		b.WriteString(" | rolledBack=true")
	}
	if len(res.EditedFiles) > 0 {
		b.WriteString(" | edited=")
		if len(res.Diffs) > 0 {
			writeEditedFileCount(b, len(res.EditedFiles))
		} else {
			shown := 0
			usedBytes := 0
			for _, f := range res.EditedFiles {
				if shown >= maxEditedFooterPaths {
					break
				}
				addBytes := len(f)
				if shown > 0 {
					addBytes++ // comma separator
				}
				if usedBytes+addBytes > maxEditedFooterBytes {
					break
				}
				if shown > 0 {
					b.WriteByte(',')
				}
				b.WriteString(f)
				usedBytes += addBytes
				shown++
			}
			if shown == 0 {
				writeEditedFileCount(b, len(res.EditedFiles))
			} else if shown < len(res.EditedFiles) {
				b.WriteString(" (+")
				appendInt(b, int64(len(res.EditedFiles)-shown))
				b.WriteString(" more)")
			}
		}
	}
	b.WriteByte(']')
}
