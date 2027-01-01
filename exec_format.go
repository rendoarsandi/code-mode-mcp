package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

func appendQuoted(b *strings.Builder, s string) {
	var stack [128]byte
	b.Write(strconv.AppendQuote(stack[:0], s))
}

func appendInt(b *strings.Builder, n int64) {
	var stack [24]byte
	b.Write(strconv.AppendInt(stack[:0], n, 10))
}

func appendUint(b *strings.Builder, n uint64) {
	var stack [24]byte
	b.Write(strconv.AppendUint(stack[:0], n, 10))
}

func decimalLen(n int) int {
	var u uint64
	d := 1
	if n < 0 {
		d = 2
		u = uint64(-n)
	} else {
		u = uint64(n)
	}
	for u >= 10 {
		u /= 10
		d++
	}
	return d
}

func marshalCompactNoEscape(v any) string {
	return marshalCompactNoEscapeDirect(v)
}

func formatOutputContinuationHintSuffix(res ExecResult) string {
	var b strings.Builder
	if res.SessionId != "" && res.SessionId != getServerDefaultSession() {
		b.WriteString(", sessionId: ")
		appendQuoted(&b, res.SessionId)
	}
	if res.resolvedCwd != "" {
		var implicitCwd string
		if res.SessionId != "" {
			implicitCwd = strings.TrimSpace(globalSessionPool.peekCwd(res.SessionId, true))
		}
		if implicitCwd == "" {
			implicitCwd = strings.TrimSpace(getConfiguredRoot())
		}
		if implicitCwd == "" {
			implicitCwd = strings.TrimSpace(os.Getenv("CODE_MODE_CWD"))
		}
		if implicitCwd == "" {
			b.WriteString(", cwd: ")
			appendQuoted(&b, res.resolvedCwd)
		} else if canon, err := resolveCanonicalDir(implicitCwd); err != nil || canon != res.resolvedCwd {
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
	maxEditedFooterPaths  = 8
	maxEditedFooterBytes  = 256
	maxMetaTotalBytes     = 512
	inlinePrefixSuffixLen = len("=> ") + len("\n")
)

func stdoutTruncationNoticeMaxLen(totalBytes int, maxOutClamped bool, sessionID, resolvedCwd string) int {
	// Matches writeExecTruncationNotice with outputId of length 36 ("out_" + 32 hex chars) and worst-case digit counts.
	const (
		quotedOutputIDLen = 38 // "out_<32 hex>"
		staticLen         = len("[truncated: showed / bytes ( dropped) | next: code_read({ outputId: , outputOffset: ]\n")
	)
	digits := decimalLen(max(totalBytes, 0))
	n := staticLen + digits*4 + quotedOutputIDLen
	if maxOutClamped {
		n += len(" | maxOutputBytes capped at ") + decimalLen(maxOutByteLimit)
	}
	hintSuffix := formatOutputContinuationHintSuffix(ExecResult{
		SessionId:   sessionID,
		resolvedCwd: resolvedCwd,
	})
	n += len(hintSuffix)
	return n
}

func writeEditedFileCount(b *strings.Builder, n int) {
	appendInt(b, int64(n))
	if n == 1 {
		b.WriteString(" file")
	} else {
		b.WriteString(" files")
	}
}

func formatExecMeta(res ExecResult) string {
	var b strings.Builder
	writeExecMeta(&b, res)
	return b.String()
}

func execMetaLen(res ExecResult, compactEdited bool) int {
	var b strings.Builder
	writeExecMetaWithCompact(&b, res, compactEdited)
	return b.Len()
}

func writeExecMeta(b *strings.Builder, res ExecResult) {
	writeExecMetaWithCompact(b, res, len(res.Diffs) > 0)
}

func writeExecMetaWithCompact(b *strings.Builder, res ExecResult, compactEdited bool) {
	startLen := b.Len()
	b.WriteByte('[')
	appendInt(b, res.DurationMs)
	b.WriteString("ms")
	if res.SessionId != "" {
		b.WriteString(" | session=")
		sess := res.SessionId
		const maxSessionMetaBytes = 128
		if len(sess) > maxSessionMetaBytes {
			sess = trimUTF8Prefix(sess, maxSessionMetaBytes-3) + "..."
		}
		b.WriteString(sess)
	}
	if res.DryRun {
		b.WriteString(" | dryRun=true")
	}
	if res.RolledBack {
		b.WriteString(" | rolledBack=true")
	}
	if len(res.EditedFiles) > 0 {
		b.WriteString(" | edited=")
		if compactEdited || len(res.Diffs) > 0 {
			writeEditedFileCount(b, len(res.EditedFiles))
		} else {
			maxEdited := maxEditedFooterBytes
			if remainMeta := maxMetaTotalBytes - (b.Len() - startLen) - 1; remainMeta < maxEdited {
				maxEdited = max(remainMeta, 24)
			}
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
				if usedBytes+addBytes > maxEdited {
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

func errorTruncationFooterMaxLen(outputID string, origLen int, hintSuffix string) int {
	if outputID == "" {
		return len("[error truncated: showed / bytes]\n") + decimalLen(origLen)*2
	}
	const staticLen = len("[error truncated: showed / bytes ( dropped) | full: code_read({ outputId: , outputOffset: ]\n")
	var qbuf [128]byte
	quotedIDLen := len(strconv.AppendQuote(qbuf[:0], outputID))
	origDigits := decimalLen(origLen)
	return staticLen + origDigits*4 + quotedIDLen + len(hintSuffix)
}

func writeErrorTruncationFooter(b *strings.Builder, outputID string, shown, origLen int, hintSuffix string) {
	if outputID == "" {
		b.WriteString("[error truncated: showed ")
		appendInt(b, int64(shown))
		b.WriteByte('/')
		appendInt(b, int64(origLen))
		b.WriteString(" bytes]\n")
		return
	}
	dropped := max(origLen-shown, 0)
	b.WriteString("[error truncated: showed ")
	appendInt(b, int64(shown))
	b.WriteByte('/')
	appendInt(b, int64(origLen))
	b.WriteString(" bytes (")
	appendInt(b, int64(dropped))
	b.WriteString(" dropped) | full: code_read({ outputId: ")
	appendQuoted(b, outputID)
	b.WriteString(", outputOffset: ")
	appendInt(b, int64(shown))
	b.WriteString(hintSuffix)
	b.WriteString("]\n")
}

func renderExecErrorBudgeted(res ExecResult, budget int) string {
	if res.Error == "" || budget <= 0 {
		return ""
	}
	var prefix strings.Builder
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
			fmt.Fprintf(&prefix, "[rolled back before error (no files changed): %s]\n", summary)
		} else {
			fmt.Fprintf(&prefix, "[completed before error: %s]\n", summary)
		}
	}
	errTrimmed := strings.TrimRight(res.Error, "\n")
	const header = "--- error ---\n"

	// Fast path: full error block fits within budget.
	fullLen := prefix.Len() + len(header) + len(errTrimmed) + 1
	if fullLen <= budget {
		var b strings.Builder
		b.Grow(fullLen)
		b.WriteString(prefix.String())
		b.WriteString(header)
		b.WriteString(errTrimmed)
		b.WriteByte('\n')
		return b.String()
	}

	// Budgeted path: keep prefix (capped if huge), header, truncated UTF-8 error text, and continuation footer.
	var b strings.Builder
	b.Grow(budget)
	prefixStr := prefix.String()
	if len(prefixStr) > budget/4 {
		prefixStr = ""
	}
	b.WriteString(prefixStr)
	rem := budget - b.Len()
	if rem < len(header)+2 {
		return b.String()
	}
	b.WriteString(header)
	rem -= len(header)

	hintSuffix := ""
	if res.errorOutputId != "" {
		hintSuffix = formatOutputContinuationHintSuffix(res)
	}
	footerMax := errorTruncationFooterMaxLen(res.errorOutputId, len(errTrimmed), hintSuffix)
	textBudget := rem - footerMax - 1 // -1 for "\n" after errTrimmed
	if textBudget > 0 {
		shownText := trimUTF8Prefix(errTrimmed, textBudget)
		b.WriteString(shownText)
		b.WriteByte('\n')
		writeErrorTruncationFooter(&b, res.errorOutputId, len(shownText), len(errTrimmed), hintSuffix)
		return b.String()
	}
	// Extreme tight budget: fit raw UTF-8 prefix without verbose footer.
	if rem > 1 {
		b.WriteString(trimUTF8Prefix(errTrimmed, rem-1))
		b.WriteByte('\n')
	}
	return b.String()
}

func cacheOversizedError(res *ExecResult, sessionID, root string, errorBudget int) {
	if res.Error == "" || res.errorOutputId != "" {
		return
	}
	errTrimmed := strings.TrimRight(res.Error, "\n")
	if len(errTrimmed)+len("--- error ---\n")+1 <= errorBudget {
		return
	}
	res.errorOutputId = globalOutputCache.put(errTrimmed, sessionID, root)
}

func renderExecDiagnosticsBudgeted(res ExecResult, budget int) string {
	if budget <= 0 || (len(res.SyntaxWarnings) == 0 && len(res.FailedChecks) == 0 && len(res.RunningJobs) == 0) {
		return ""
	}
	var b strings.Builder
	if len(res.SyntaxWarnings) > 0 {
		writeBudgetedBulletSection(&b, fmt.Sprintf("[SYNTAX WARNINGS (%d) — fix before running tests:]\n", len(res.SyntaxWarnings)), res.SyntaxWarnings, budget-b.Len())
	}
	if len(res.FailedChecks) > 0 {
		writeBudgetedBulletSection(&b, fmt.Sprintf("[FAILED CHECKS (%d) — do NOT ignore:]\n", len(res.FailedChecks)), res.FailedChecks, budget-b.Len())
	}
	if len(res.RunningJobs) > 0 && budget-b.Len() >= 24 {
		writeBudgetedRunningJobs(&b, res.RunningJobs, budget-b.Len())
	}
	return b.String()
}

func writeBudgetedBulletSection(b *strings.Builder, header string, items []string, budget int) {
	if len(items) == 0 || budget < len(header)+8 {
		return
	}
	b.WriteString(header)
	rem := budget - len(header)
	for i, item := range items {
		lineLen := 4 + len(item) + 1 // "  - " + item + "\n"
		remAfter := len(items) - i - 1
		moreReserve := 0
		if remAfter > 0 {
			moreReserve = len("  - ... (+ more)\n") + decimalLen(remAfter)
		}
		if lineLen+moreReserve <= rem {
			b.WriteString("  - ")
			b.WriteString(item)
			b.WriteByte('\n')
			rem -= lineLen
			continue
		}
		if i == 0 && rem > 16 {
			// Fit truncated first item plus remaining count if any.
			availItem := rem - 5 - moreReserve - 3 // "  - " + "\n" + "..."
			if availItem > 8 {
				b.WriteString("  - ")
				b.WriteString(trimUTF8Prefix(item, availItem))
				b.WriteString("...\n")
				rem -= 5 + len(trimUTF8Prefix(item, availItem)) + 3
				if remAfter > 0 {
					moreLine := fmt.Sprintf("  - ... (+%d more)\n", remAfter)
					if len(moreLine) <= rem {
						b.WriteString(moreLine)
					}
				}
				return
			}
		}
		moreLine := fmt.Sprintf("  - ... (+%d more)\n", len(items)-i)
		if len(moreLine) <= rem {
			b.WriteString(moreLine)
		}
		return
	}
}

func writeBudgetedRunningJobs(b *strings.Builder, jobs []JobSummary, budget int) {
	const prefix = "[running jobs: "
	const suffix = "]\n"
	if budget < len(prefix)+len(suffix)+4 {
		return
	}
	var line strings.Builder
	line.WriteString(prefix)
	avail := budget - len(prefix) - len(suffix)
	used := 0
	shown := 0
	for i, j := range jobs {
		part := fmt.Sprintf("#%d %q (%dms)", j.ID, j.Cmd, j.ElapsedMs)
		sepLen := 0
		if shown > 0 {
			sepLen = 2 // ", "
		}
		remAfter := len(jobs) - i - 1
		moreReserve := 0
		if remAfter > 0 {
			moreReserve = len(" (+ more)") + decimalLen(remAfter)
		}
		if used+sepLen+len(part)+moreReserve > avail {
			if shown == 0 {
				note := fmt.Sprintf("%d running", len(jobs))
				if len(note) <= avail {
					line.WriteString(note)
				} else {
					return
				}
			} else {
				fmt.Fprintf(&line, " (+%d more)", len(jobs)-shown)
			}
			line.WriteString(suffix)
			b.WriteString(line.String())
			return
		}
		if shown > 0 {
			line.WriteString(", ")
			used += 2
		}
		line.WriteString(part)
		used += len(part)
		shown++
	}
	line.WriteString(suffix)
	b.WriteString(line.String())
}

func renderExecDiffsBudgeted(diffs []string, budget int) string {
	out, _ := renderExecDiffsBudgetedWithCount(diffs, budget)
	return out
}

func renderExecDiffsBudgetedWithCount(diffs []string, budget int) (string, int) {
	if len(diffs) == 0 || budget <= 0 {
		return "", 0
	}
	const header = "--- diffs ---\n"
	if budget < len(header)+4 {
		return "", 0
	}
	// Fast path: check if all diffs fit as-is.
	total := len(header)
	for _, d := range diffs {
		total += len(strings.TrimRight(d, "\n")) + 1
	}
	if total <= budget {
		var b strings.Builder
		b.Grow(total)
		b.WriteString(header)
		for _, d := range diffs {
			b.WriteString(strings.TrimRight(d, "\n"))
			b.WriteByte('\n')
		}
		return b.String(), len(diffs)
	}

	// Budgeted fallback (for direct formatExecResult calls or over-budget diffs).
	var b strings.Builder
	b.Grow(budget)
	b.WriteString(header)
	rem := budget - len(header)
	omitted := 0
	shownFull := 0
	for i, d := range diffs {
		trimmed := strings.TrimRight(d, "\n")
		entryLen := len(trimmed) + 1
		remAfter := len(diffs) - i - 1
		moreReserve := 0
		if remAfter > 0 {
			moreReserve = len("... (+ more edited files omitted from diffs)\n") + decimalLen(remAfter+1)
		}
		if entryLen+moreReserve <= rem {
			b.WriteString(trimmed)
			b.WriteByte('\n')
			rem -= entryLen
			shownFull++
			continue
		}
		if i == 0 && rem > 32 {
			// Fit trimmed prefix of the first diff entry.
			cut := rem - moreReserve - len("\n... [diff truncated]\n")
			if cut > 16 {
				b.WriteString(trimUTF8Prefix(trimmed, cut))
				b.WriteString("\n... [diff truncated]\n")
				rem = budget - b.Len()
				omitted = remAfter
				break
			}
		}
		omitted = len(diffs) - i
		break
	}
	if omitted > 0 {
		note := fmt.Sprintf("... (+%d more edited files omitted from diffs)\n", omitted)
		if len(note) <= budget-b.Len() {
			b.WriteString(note)
		}
	}
	return b.String(), shownFull
}

func diffEntryCoveredFile(entry string) (string, bool) {
	trimmed := strings.TrimRight(entry, "\n")
	if trimmed == "" || strings.HasPrefix(trimmed, "... (+") {
		return "", false
	}
	if strings.HasPrefix(trimmed, "--- a/") {
		firstLine := trimmed
		if nl := strings.IndexByte(trimmed, '\n'); nl >= 0 {
			firstLine = trimmed[:nl]
		}
		path := firstLine[len("--- a/"):]
		return path, path != ""
	}
	if strings.IndexByte(trimmed, '\n') < 0 && strings.HasSuffix(trimmed, " lines)") {
		if idx := strings.LastIndex(trimmed, " (+"); idx > 0 {
			return trimmed[:idx], true
		}
	}
	return "", false
}

func coveredDiffFiles(editedFiles []string, diffs []string) map[string]struct{} {
	if len(editedFiles) == 0 || len(diffs) == 0 {
		return nil
	}
	editedSet := make(map[string]struct{}, len(editedFiles))
	for _, f := range editedFiles {
		if f != "" {
			editedSet[f] = struct{}{}
		}
	}
	if len(editedSet) == 0 {
		return nil
	}
	var covered map[string]struct{}
	for _, d := range diffs {
		file, ok := diffEntryCoveredFile(d)
		if !ok {
			continue
		}
		if _, inEdited := editedSet[file]; !inEdited {
			continue
		}
		if covered == nil {
			covered = make(map[string]struct{}, len(diffs))
		}
		covered[file] = struct{}{}
	}
	return covered
}

func isEditResultMapWithDiff(m map[string]any, covered map[string]struct{}) bool {
	if len(m) < 6 || len(covered) == 0 {
		return false
	}
	diffStr, hasDiff := m["diff"].(string)
	if !hasDiff || diffStr == "" {
		return false
	}
	okVal, hasOk := m["ok"].(bool)
	if !hasOk || !okVal {
		return false
	}
	changedVal, hasChanged := m["changed"].(bool)
	if !hasChanged || !changedVal {
		return false
	}
	fileVal, hasFile := m["file"].(string)
	if !hasFile || fileVal == "" {
		return false
	}
	if _, isCovered := covered[fileVal]; !isCovered {
		return false
	}
	if _, hasDryRun := m["dryRun"].(bool); !hasDryRun {
		return false
	}
	if _, hasOcc := extractExactIntFromAny(m["occurrences"]); hasOcc {
		return true
	}
	if _, hasStart := extractExactIntFromAny(m["startLine"]); hasStart {
		if _, hasEnd := extractExactIntFromAny(m["endLine"]); hasEnd {
			return true
		}
	}
	return false
}

func copyMapWithoutDiff(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)-1)
	for k, v := range m {
		if k == "diff" {
			continue
		}
		out[k] = v
	}
	return out
}

func deduplicateInlineEditDiffs(v any, covered map[string]struct{}) any {
	if v == nil || len(covered) == 0 {
		return v
	}
	out, _ := deduplicateInlineEditDiffsAtDepth(v, covered, 0)
	return out
}

func deduplicateInlineEditDiffsAtDepth(v any, covered map[string]struct{}, depth int) (any, bool) {
	if v == nil || depth > maxCompactObjectDepth {
		return v, false
	}
	switch x := v.(type) {
	case map[string]any:
		if isEditResultMapWithDiff(x, covered) {
			return copyMapWithoutDiff(x), true
		}
		if depth >= maxCompactObjectDepth || len(x) == 0 {
			return x, false
		}
		var out map[string]any
		for k, val := range x {
			nv, changed := deduplicateInlineEditDiffsAtDepth(val, covered, depth+1)
			if changed {
				if out == nil {
					out = make(map[string]any, len(x))
					for ek, ev := range x {
						out[ek] = ev
					}
				}
				out[k] = nv
			}
		}
		if out != nil {
			return out, true
		}
		return x, false
	case []map[string]any:
		if len(x) == 0 {
			return x, false
		}
		var out []map[string]any
		for i, m := range x {
			if isEditResultMapWithDiff(m, covered) {
				if out == nil {
					out = make([]map[string]any, len(x))
					copy(out, x)
				}
				out[i] = copyMapWithoutDiff(m)
				continue
			}
			if depth < maxCompactObjectDepth {
				if nv, changed := deduplicateInlineEditDiffsAtDepth(m, covered, depth+1); changed {
					if nm, ok := nv.(map[string]any); ok {
						if out == nil {
							out = make([]map[string]any, len(x))
							copy(out, x)
						}
						out[i] = nm
					}
				}
			}
		}
		if out != nil {
			return out, true
		}
		return x, false
	case []any:
		if len(x) == 0 {
			return x, false
		}
		var out []any
		for i, elem := range x {
			if m, ok := elem.(map[string]any); ok && isEditResultMapWithDiff(m, covered) {
				if out == nil {
					out = make([]any, len(x))
					copy(out, x)
				}
				out[i] = copyMapWithoutDiff(m)
				continue
			}
			if depth < maxCompactObjectDepth {
				if nv, changed := deduplicateInlineEditDiffsAtDepth(elem, covered, depth+1); changed {
					if out == nil {
						out = make([]any, len(x))
						copy(out, x)
					}
					out[i] = nv
				}
			}
		}
		if out != nil {
			return out, true
		}
		return x, false
	default:
		return v, false
	}
}

func renderExecStdoutBudgeted(res ExecResult, budget int) string {
	if budget <= 0 {
		return ""
	}
	var notice strings.Builder
	writeExecTruncationNotice(&notice, res)
	noticeStr := notice.String()

	trimmedStdout := ""
	if res.Stdout != "" {
		trimmedStdout = strings.TrimRight(res.Stdout, "\n")
	}

	fullLen := len(noticeStr)
	if res.Stdout != "" {
		fullLen += len(trimmedStdout) + 1
	}
	if fullLen <= budget {
		var b strings.Builder
		b.Grow(fullLen)
		if res.Stdout != "" {
			b.WriteString(trimmedStdout)
			b.WriteByte('\n')
		}
		b.WriteString(noticeStr)
		return b.String()
	}

	// Stdout + notice exceeded remaining envelope budget: trim stdout cleanly at UTF-8 boundary.
	if res.Stdout == "" {
		if len(noticeStr) <= budget {
			return noticeStr
		}
		if res.Truncated {
			compact := formatCompactTruncationNotice(res, 0)
			if len(compact) <= budget {
				return compact
			}
		}
		return ""
	}
	if !res.Truncated {
		origTotal := res.TotalBytes
		if origTotal <= 0 {
			origTotal = len(res.Stdout)
		}
		// Compute a compact truncation notice that fits inside budget.
		shortNotice := fmt.Sprintf("[truncated: showed %d/%d bytes]\n", origTotal, origTotal)
		if len(shortNotice) >= budget {
			if budget > 1 {
				return trimUTF8Prefix(trimmedStdout, budget-1) + "\n"
			}
			return ""
		}
		stdoutBudget := budget - len(shortNotice) - 1
		shown := snapHeadPrefix(trimmedStdout, stdoutBudget)
		shown = strings.TrimRight(shown, "\n")
		actualNotice := fmt.Sprintf("[truncated: showed %d/%d bytes]\n", len(shown), origTotal)
		var b strings.Builder
		b.Grow(len(shown) + 1 + len(actualNotice))
		if len(shown) > 0 {
			b.WriteString(shown)
			b.WriteByte('\n')
		}
		b.WriteString(actualNotice)
		return b.String()
	}

	buildFullNotice := func(shown string) string {
		adjusted := res
		adjusted.Stdout = shown
		adjusted.ShownBytes = len(shown)
		if res.OutputId != "" || res.NextOffset > 0 {
			adjusted.NextOffset = adjustedNextOffset(res, len(shown))
		}
		var nb strings.Builder
		writeExecTruncationNotice(&nb, adjusted)
		return nb.String()
	}
	if out, ok := renderTruncatedStdoutWithNotice(trimmedStdout, budget, buildFullNotice, len(noticeStr)); ok {
		return out
	}

	initialCompact := formatCompactTruncationNotice(res, 0)
	if out, ok := renderTruncatedStdoutWithNotice(trimmedStdout, budget, func(shown string) string {
		return formatCompactTruncationNotice(res, len(shown))
	}, len(initialCompact)); ok {
		return out
	}

	if budget > 1 {
		return trimUTF8Prefix(trimmedStdout, budget-1) + "\n"
	}
	return ""
}

func adjustedNextOffset(res ExecResult, shownLen int) int {
	nextOff := res.OutputOffset + shownLen
	if res.NextOffset > 0 && nextOff > res.NextOffset {
		nextOff = res.NextOffset
	}
	return nextOff
}

func formatCompactTruncationNotice(res ExecResult, shownLen int) string {
	if res.OutputId != "" {
		return fmt.Sprintf("[truncated | outputId=%s nextOffset=%d]\n", res.OutputId, adjustedNextOffset(res, shownLen))
	}
	total := res.TotalBytes
	if total <= 0 {
		total = len(res.Stdout)
	}
	return fmt.Sprintf("[truncated: showed %d/%d bytes]\n", shownLen, total)
}

func renderTruncatedStdoutWithNotice(trimmedStdout string, budget int, buildNotice func(shown string) string, initialNoticeLen int) (string, bool) {
	curNoticeLen := initialNoticeLen
	for range 2 {
		stdoutBudget := budget - curNoticeLen - 1
		shown := ""
		if stdoutBudget > 0 {
			shown = snapHeadPrefix(trimmedStdout, stdoutBudget)
			shown = strings.TrimRight(shown, "\n")
		}
		notice := buildNotice(shown)
		needed := len(notice)
		if len(shown) > 0 {
			needed += len(shown) + 1
		}
		if needed <= budget {
			var b strings.Builder
			b.Grow(needed)
			if len(shown) > 0 {
				b.WriteString(shown)
				b.WriteByte('\n')
			}
			b.WriteString(notice)
			return b.String(), true
		}
		curNoticeLen = len(notice)
	}
	return "", false
}

func execDiffsNaturalLen(diffs []string) int {
	if len(diffs) == 0 {
		return 0
	}
	n := len("--- diffs ---\n")
	for _, d := range diffs {
		n += len(strings.TrimRight(d, "\n")) + 1
	}
	return n
}

func execStdoutBlockLen(res ExecResult, budget int) int {
	if budget <= 0 {
		return 0
	}
	var notice strings.Builder
	writeExecTruncationNotice(&notice, res)
	fullLen := notice.Len()
	if res.Stdout != "" {
		fullLen += len(strings.TrimRight(res.Stdout, "\n")) + 1
	}
	if fullLen <= budget {
		return fullLen
	}
	return len(renderExecStdoutBudgeted(res, budget))
}

// formatExecResult renders ExecResult as compact plain text without JSON-escaping stdout/diffs,
// enforcing a unified priority-budgeted envelope capped at maxOutByteLimit (10,000 bytes).
func formatExecResult(res ExecResult) string {
	// Priority 1: Exact metadata footer.
	meta := formatExecMeta(res)
	remain := max(maxOutByteLimit-len(meta), 0)

	// Fast path: common success case (no error/diagnostics) whose stdout + diffs fit within remain.
	// Writes directly into one strings.Builder without intermediate section string allocations.
	if res.Error == "" && len(res.SyntaxWarnings) == 0 && len(res.FailedChecks) == 0 && len(res.RunningJobs) == 0 {
		var notice strings.Builder
		writeExecTruncationNotice(&notice, res)
		trimmedStdout := ""
		stdoutBlockLen := notice.Len()
		if res.Stdout != "" {
			trimmedStdout = strings.TrimRight(res.Stdout, "\n")
			stdoutBlockLen += len(trimmedStdout) + 1
		}
		diffsLen := execDiffsNaturalLen(res.Diffs)
		if stdoutBlockLen+diffsLen <= remain {
			tailReserved := diffsLen + len(meta)
			envelopeRemain := remain - stdoutBlockLen - diffsLen
			avail := inlineResultAvailableBytes(res, stdoutBlockLen, tailReserved, envelopeRemain)
			estInline := 0
			if res.Result != nil {
				if res.Truncated {
					estInline = len("[result omitted: stdout truncated]\n")
				} else if res.hasRenderedResult && res.renderedDiffsShown == len(res.Diffs) && len(res.renderedResult)+inlinePrefixSuffixLen <= avail {
					estInline = len(res.renderedResult) + inlinePrefixSuffixLen
				} else {
					estInline = min(avail, 512)
				}
			}
			var b strings.Builder
			b.Grow(min(stdoutBlockLen+estInline+diffsLen+len(meta), maxOutByteLimit))
			if res.Stdout != "" {
				b.WriteString(trimmedStdout)
				b.WriteByte('\n')
			}
			if notice.Len() > 0 {
				b.WriteString(notice.String())
			}
			writeExecInlineResultBudgetedWithDiffs(&b, res, stdoutBlockLen, tailReserved, envelopeRemain, len(res.Diffs))
			if len(res.Diffs) > 0 {
				b.WriteString("--- diffs ---\n")
				for _, d := range res.Diffs {
					b.WriteString(strings.TrimRight(d, "\n"))
					b.WriteByte('\n')
				}
			}
			b.WriteString(meta)
			if b.Len() <= maxOutByteLimit {
				return b.String()
			}
		}
	}

	// Priority 2: Critical sections (Error + Diagnostics).
	diagReserve := 0
	if len(res.SyntaxWarnings) > 0 || len(res.FailedChecks) > 0 || len(res.RunningJobs) > 0 {
		diagReserve = min(remain/3, 1500)
	}
	errBudget := remain
	if res.Error != "" && diagReserve > 0 {
		errBudget = remain - diagReserve
	}
	errorBlock := renderExecErrorBudgeted(res, errBudget)
	remain -= len(errorBlock)

	diagBlock := renderExecDiagnosticsBudgeted(res, remain)
	remain -= len(diagBlock)

	// Priority 3: Diffs (capped if both huge stdout and huge diffs are passed directly).
	diffsBudget := remain
	if res.Stdout != "" && len(res.Diffs) > 0 {
		// If stdout + diffs both fit in remain, diffs take their full natural size;
		// only split if combined size would overflow remain.
		stdoutNatural := len(strings.TrimRight(res.Stdout, "\n")) + 1
		diffsNatural := len("--- diffs ---\n")
		for _, d := range res.Diffs {
			diffsNatural += len(strings.TrimRight(d, "\n")) + 1
		}
		if stdoutNatural+diffsNatural > remain {
			diffsBudget = min(diffsNatural, max(remain/2, min(remain, 1500)))
		}
	}
	diffsBlock, diffsShown := renderExecDiffsBudgetedWithCount(res.Diffs, diffsBudget)
	remain -= len(diffsBlock)

	// Priority 4: Stdout + truncation notice.
	stdoutBlock := renderExecStdoutBudgeted(res, remain)
	remain -= len(stdoutBlock)

	// Priority 5: Inline return value using exact remaining envelope & maxOut budget.
	tailReserved := len(diffsBlock) + len(diagBlock) + len(errorBlock) + len(meta)
	inlineBlock := renderExecInlineResultBudgetedWithDiffs(res, len(stdoutBlock), tailReserved, remain, diffsShown)

	var b strings.Builder
	totalLen := len(stdoutBlock) + len(inlineBlock) + len(diffsBlock) + len(diagBlock) + len(errorBlock) + len(meta)
	b.Grow(min(totalLen, maxOutByteLimit))
	b.WriteString(stdoutBlock)
	b.WriteString(inlineBlock)
	b.WriteString(diffsBlock)
	b.WriteString(diagBlock)
	b.WriteString(errorBlock)
	b.WriteString(meta)

	// Final hard length invariant: never exceed maxOutByteLimit.
	if b.Len() > maxOutByteLimit {
		bodyMax := max(maxOutByteLimit-len(meta), 0)
		out := b.String()
		body := out[:len(out)-len(meta)]
		if bodyMax > 1 {
			body = trimUTF8Prefix(body, bodyMax-1) + "\n"
		} else {
			body = ""
		}
		return body + meta
	}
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
	if res.OutputId != "" {
		fmt.Fprintf(b, "[truncated: showed %d/%d bytes (%d dropped)%s | next: %s]\n",
			shown, res.TotalBytes, dropped, clampNote, formatOutputContinuationHint(res))
	} else {
		fmt.Fprintf(b, "[truncated: showed %d/%d bytes (%d dropped)%s]\n",
			shown, res.TotalBytes, dropped, clampNote)
	}
}

func renderInlineResult(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if m, ok := v.(map[string]any); ok {
		if cm, ok := classifyMultilineMap(m); ok {
			return renderClassifiedMultilineMapFull(cm)
		}
	}
	if items, ok := extractMultilineSliceItems(v); ok {
		return renderMultilineSliceFull(items)
	}
	if ss, ok := extractSearchSlice(v); ok {
		return renderSearchSliceFull(ss)
	}
	if shItems, ok := extractShellResultSlice(v); ok {
		return renderShellResultSliceFull(shItems)
	}
	if jobItems, ok := extractJobSummarySlice(v); ok {
		return renderJobSummarySliceFull(jobItems)
	}
	if ts, ok := extractTabularSlice(v); ok {
		return renderTabularSliceFull(ts)
	}
	if sv, ok := extractStringSliceView(v); ok {
		return renderStringSliceFull(sv)
	}
	return marshalCompactNoEscape(v)
}

func renderInlineResultWithSpans(v any, budget int) (string, []renderedMapFieldSpan) {
	s, spans, _ := renderInlineResultWithMeta(v, budget)
	return s, spans
}

type classifiedSliceKind uint8

const (
	classifiedSliceNone classifiedSliceKind = iota
	classifiedSliceMultiline
	classifiedSliceSearch
	classifiedSliceShell
	classifiedSliceJob
	classifiedSliceTabular
	classifiedSliceString
)

type classifiedSlice struct {
	kind    classifiedSliceKind
	mlItems []multilineSliceItem
	search  searchSlice
	shell   []shellResultView
	jobs    []JobSummary
	tab     tabularSlice
	str     stringSliceView
}

func renderInlineResultWithMeta(v any, budget int) (string, []renderedMapFieldSpan, *classifiedMultilineMap) {
	s, spans, cm, _ := renderInlineResultWithSliceMeta(v, budget)
	return s, spans, cm
}

func renderInlineResultWithSliceMeta(v any, budget int) (string, []renderedMapFieldSpan, *classifiedMultilineMap, *classifiedSlice) {
	if s, ok := v.(string); ok {
		return s, nil, nil, nil
	}
	if m, ok := v.(map[string]any); ok {
		if cm, ok := classifyMultilineMap(m); ok {
			return renderClassifiedMultilineMapFull(cm), nil, cm, nil
		}
		s, spans := marshalCompactMapWithSpans(m, budget)
		return s, spans, nil, nil
	}
	if items, ok := extractMultilineSliceItems(v); ok {
		return renderMultilineSliceFull(items), nil, nil, &classifiedSlice{kind: classifiedSliceMultiline, mlItems: items}
	}
	if ss, ok := extractSearchSlice(v); ok {
		return renderSearchSliceFull(ss), nil, nil, &classifiedSlice{kind: classifiedSliceSearch, search: ss}
	}
	if shItems, ok := extractShellResultSlice(v); ok {
		return renderShellResultSliceFull(shItems), nil, nil, &classifiedSlice{kind: classifiedSliceShell, shell: shItems}
	}
	if jobItems, ok := extractJobSummarySlice(v); ok {
		return renderJobSummarySliceFull(jobItems), nil, nil, &classifiedSlice{kind: classifiedSliceJob, jobs: jobItems}
	}
	if ts, ok := extractTabularSlice(v); ok {
		return renderTabularSliceFull(ts), nil, nil, &classifiedSlice{kind: classifiedSliceTabular, tab: ts}
	}
	if sv, ok := extractStringSliceView(v); ok {
		return renderStringSliceFull(sv), nil, nil, &classifiedSlice{kind: classifiedSliceString, str: sv}
	}
	return marshalCompactNoEscape(v), nil, nil, nil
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
	bp := getCompactJSONScannerBuf(len(trimmed))
	defer putCompactJSONScannerBuf(bp)
	out, ok := appendCompactJSON((*bp)[:0], trimmed)
	if !ok {
		return s, false
	}
	*bp = out
	if len(out) >= len(s) {
		return s, false
	}
	return string(out), true
}

var renderInlineResultHook func()

func renderInlineResultForBudgetWithSpans(v any, budget int) (string, []renderedMapFieldSpan) {
	if renderInlineResultHook != nil {
		renderInlineResultHook()
	}
	s, spans := renderInlineResultWithSpans(v, budget)
	if len(s) <= budget {
		return s, spans
	}
	if compacted, ok := compactPrettyJSONString(s); ok {
		return compacted, nil
	}
	return s, spans
}

func renderInlineResultForBudgetWithMeta(v any, budget int) (string, []renderedMapFieldSpan, *classifiedMultilineMap) {
	s, spans, cm, _ := renderInlineResultForBudgetWithSliceMeta(v, budget)
	return s, spans, cm
}

func renderInlineResultForBudgetWithSliceMeta(v any, budget int) (string, []renderedMapFieldSpan, *classifiedMultilineMap, *classifiedSlice) {
	if renderInlineResultHook != nil {
		renderInlineResultHook()
	}
	s, spans, cm, cs := renderInlineResultWithSliceMeta(v, budget)
	if len(s) <= budget {
		return s, spans, cm, cs
	}
	if cm == nil && cs == nil {
		if compacted, ok := compactPrettyJSONString(s); ok {
			return compacted, nil, nil, nil
		}
	}
	return s, spans, cm, cs
}

func inlineResultAvailableBytes(res ExecResult, stdoutBlockLen, tailReserved, envelopeRemain int) int {
	maxInline := res.maxOut
	if maxInline <= 0 {
		maxInline = defaultMaxOutByte
	}
	avail := min(maxInline-stdoutBlockLen-tailReserved, envelopeRemain)
	return max(avail, 0)
}

func cacheTruncatedInlineResultWithBudgets(res *ExecResult, sessionID, root string, stdoutBlockLen, tailReserved, envelopeRemain int) {
	cacheTruncatedInlineResultWithBudgetsAndDiffs(res, sessionID, root, stdoutBlockLen, tailReserved, envelopeRemain, len(res.Diffs))
}

func cacheTruncatedInlineResultWithBudgetsAndDiffs(res *ExecResult, sessionID, root string, stdoutBlockLen, tailReserved, envelopeRemain, diffsShown int) {
	if res.Truncated || res.Result == nil {
		return
	}
	avail := inlineResultAvailableBytes(*res, stdoutBlockLen, tailReserved, envelopeRemain)
	valBudget := max(avail-inlinePrefixSuffixLen, 0)

	if diffsShown > len(res.Diffs) {
		diffsShown = len(res.Diffs)
	}
	inlineVal := res.Result
	if diffsShown > 0 {
		covered := coveredDiffFiles(res.EditedFiles, res.Diffs[:diffsShown])
		inlineVal = deduplicateInlineEditDiffs(res.Result, covered)
	}

	rendered, spans, cm, cs := renderInlineResultForBudgetWithSliceMeta(inlineVal, valBudget)
	res.renderedResult = rendered
	res.renderedMapFields = spans
	res.classifiedMap = cm
	res.classifiedSlice = cs
	res.hasRenderedResult = true
	res.renderedDiffsShown = diffsShown
	if len(rendered) <= valBudget {
		return
	}
	res.resultOutputId = globalOutputCache.put(rendered, sessionID, root)
}

func cacheTruncatedInlineResult(res *ExecResult, sessionID, root string) {
	if res.Truncated || res.Result == nil {
		return
	}
	metaLen := len(formatExecMeta(*res))
	remain := max(maxOutByteLimit-metaLen, 0)
	diagReserve := 0
	if len(res.SyntaxWarnings) > 0 || len(res.FailedChecks) > 0 || len(res.RunningJobs) > 0 {
		diagReserve = min(remain/3, 1500)
	}
	errBudget := remain
	if res.Error != "" && diagReserve > 0 {
		errBudget = remain - diagReserve
	}
	errLen := len(renderExecErrorBudgeted(*res, errBudget))
	remain -= errLen
	diagLen := len(renderExecDiagnosticsBudgeted(*res, remain))
	remain -= diagLen
	diffsLen := execDiffsNaturalLen(res.Diffs)
	diffsShown := len(res.Diffs)
	if diffsLen > remain {
		var diffsBlock string
		diffsBlock, diffsShown = renderExecDiffsBudgetedWithCount(res.Diffs, remain)
		diffsLen = len(diffsBlock)
	}
	remain -= diffsLen
	stdoutLen := execStdoutBlockLen(*res, remain)
	remain -= stdoutLen

	tailReserved := diffsLen + diagLen + errLen + metaLen
	cacheTruncatedInlineResultWithBudgetsAndDiffs(res, sessionID, root, stdoutLen, tailReserved, remain, diffsShown)
}

func countRenderedLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n") + 1
	if strings.HasSuffix(s, "\n") {
		n--
	}
	return max(n, 1)
}

func resultTruncationFooterMaxLen(outputID string, origLen, origLines int, hintSuffix string) int {
	linesExtra := 0
	if origLines > 1 {
		linesExtra = len(", / lines") + decimalLen(origLines)*2
	}
	if outputID == "" {
		return len("[result truncated: showed / bytes]\n") + decimalLen(origLen)*2 + linesExtra
	}
	const staticLen = len("[result truncated: showed ") +
		len("/") +
		len(" bytes (") +
		len(" dropped) | next: code_read({ outputId: ") +
		len(", outputOffset: ") +
		len("]\n")
	var qbuf [128]byte
	quotedIDLen := len(strconv.AppendQuote(qbuf[:0], outputID))
	origDigits := decimalLen(origLen)
	return staticLen + origDigits*4 + linesExtra + quotedIDLen + len(hintSuffix)
}

func writeResultTruncationFooter(b *strings.Builder, outputID string, shown, origLen, shownLines, origLines int, hintSuffix string) {
	b.WriteString("[result truncated: showed ")
	appendInt(b, int64(shown))
	b.WriteByte('/')
	appendInt(b, int64(origLen))
	b.WriteString(" bytes")
	if origLines > 1 {
		b.WriteString(", ")
		appendInt(b, int64(shownLines))
		b.WriteByte('/')
		appendInt(b, int64(origLines))
		b.WriteString(" lines")
	}
	if outputID == "" {
		b.WriteString("]\n")
		return
	}
	dropped := max(origLen-shown, 0)
	b.WriteString(" (")
	appendInt(b, int64(dropped))
	b.WriteString(" dropped) | next: code_read({ outputId: ")
	appendQuoted(b, outputID)
	b.WriteString(", outputOffset: ")
	appendInt(b, int64(shown))
	b.WriteString(hintSuffix)
	b.WriteString("]\n")
}

func renderExecInlineResultBudgeted(res ExecResult, stdoutBlockLen, tailReserved, envelopeRemain int) string {
	return renderExecInlineResultBudgetedWithDiffs(res, stdoutBlockLen, tailReserved, envelopeRemain, len(res.Diffs))
}

func renderExecInlineResultBudgetedWithDiffs(res ExecResult, stdoutBlockLen, tailReserved, envelopeRemain, diffsShown int) string {
	var b strings.Builder
	writeExecInlineResultBudgetedWithDiffs(&b, res, stdoutBlockLen, tailReserved, envelopeRemain, diffsShown)
	return b.String()
}

func writeExecInlineResultBudgetedWithDiffs(b *strings.Builder, res ExecResult, stdoutBlockLen, tailReserved, envelopeRemain, diffsShown int) {
	if res.Result == nil {
		return
	}
	if res.Truncated {
		const notice = "[result omitted: stdout truncated]\n"
		if len(notice) <= envelopeRemain {
			b.WriteString(notice)
		}
		return
	}
	avail := inlineResultAvailableBytes(res, stdoutBlockLen, tailReserved, envelopeRemain)
	valBudget := avail - inlinePrefixSuffixLen
	const omittedNotice = "[result omitted: stdout filled inline budget]\n"
	if valBudget <= 0 && len(res.Stdout) > 0 {
		if len(omittedNotice) <= envelopeRemain {
			b.WriteString(omittedNotice)
		}
		return
	}
	if diffsShown > len(res.Diffs) {
		diffsShown = len(res.Diffs)
	}
	inlineVal := res.Result
	inlineValReady := false
	getInlineVal := func() any {
		if !inlineValReady {
			if diffsShown > 0 {
				covered := coveredDiffFiles(res.EditedFiles, res.Diffs[:diffsShown])
				inlineVal = deduplicateInlineEditDiffs(res.Result, covered)
			}
			inlineValReady = true
		}
		return inlineVal
	}
	var rendered string
	var mapSpans []renderedMapFieldSpan
	var classifiedMap *classifiedMultilineMap
	var classifiedSl *classifiedSlice
	if res.hasRenderedResult && res.renderedDiffsShown == diffsShown {
		rendered = res.renderedResult
		mapSpans = res.renderedMapFields
		classifiedMap = res.classifiedMap
		classifiedSl = res.classifiedSlice
	} else {
		rendered, mapSpans, classifiedMap, classifiedSl = renderInlineResultForBudgetWithSliceMeta(getInlineVal(), max(valBudget, 0))
	}
	if len(rendered) <= valBudget {
		if b.Len() == 0 {
			b.Grow(inlinePrefixSuffixLen + len(rendered))
		}
		b.WriteString("=> ")
		b.WriteString(rendered)
		b.WriteByte('\n')
		return
	}
	origLen := len(rendered)
	hintSuffix := ""
	if res.resultOutputId != "" {
		hintSuffix = formatOutputContinuationHintSuffix(res)
	}
	iv := getInlineVal()
	if m, ok := iv.(map[string]any); ok && len(m) >= 1 {
		compactFooterLen := compactedResultFooterMaxLen(res.resultOutputId, origLen, len(m), hintSuffix)
		compactBudget := avail - inlinePrefixSuffixLen - compactFooterLen
		var compacted string
		var okCompact bool
		if classifiedMap != nil {
			compacted, okCompact = compactClassifiedMultilineMapForBudget(classifiedMap, compactBudget)
		} else {
			compacted, okCompact = compactInlineObjectForBudgetWithSpans(m, compactBudget, rendered, mapSpans)
		}
		if okCompact {
			if b.Len() == 0 {
				b.Grow(inlinePrefixSuffixLen + len(compacted) + compactFooterLen)
			}
			b.WriteString("=> ")
			b.WriteString(compacted)
			b.WriteByte('\n')
			writeCompactedResultFooter(b, res.resultOutputId, len(compacted), origLen, len(m), hintSuffix)
			return
		}
	} else if rv, ok := isCompactableSlice(iv); ok {
		totalItems := rv.Len()
		compactFooterLen := compactedSliceFooterMaxLen(res.resultOutputId, origLen, totalItems, hintSuffix)
		compactBudget := avail - inlinePrefixSuffixLen - compactFooterLen
		var compacted string
		var shownItems int
		var itemTruncated bool
		var okCompact bool
		if classifiedSl != nil {
			switch classifiedSl.kind {
			case classifiedSliceMultiline:
				compacted, shownItems, okCompact = compactMultilineSliceForBudget(classifiedSl.mlItems, compactBudget)
			case classifiedSliceSearch:
				compacted, shownItems, itemTruncated, okCompact = compactSearchSliceForBudget(classifiedSl.search, compactBudget)
			case classifiedSliceShell:
				compacted, shownItems, itemTruncated, okCompact = compactShellResultSliceForBudget(classifiedSl.shell, compactBudget)
			case classifiedSliceJob:
				compacted, shownItems, itemTruncated, okCompact = compactJobSummarySliceForBudget(classifiedSl.jobs, compactBudget)
			case classifiedSliceTabular:
				compacted, shownItems, itemTruncated, okCompact = compactTabularSliceForBudget(classifiedSl.tab, compactBudget)
			case classifiedSliceString:
				compacted, shownItems, itemTruncated, okCompact = compactStringSliceForBudget(classifiedSl.str, compactBudget)
			default:
				compacted, shownItems, okCompact = compactTopLevelJSONSliceForBudget(rv, compactBudget)
			}
		} else {
			compacted, shownItems, okCompact = compactTopLevelJSONSliceForBudget(rv, compactBudget)
		}
		if okCompact {
			if b.Len() == 0 {
				b.Grow(inlinePrefixSuffixLen + len(compacted) + compactFooterLen)
			}
			b.WriteString("=> ")
			b.WriteString(compacted)
			b.WriteByte('\n')
			writeCompactedSliceFooter(b, res.resultOutputId, len(compacted), origLen, shownItems, totalItems, itemTruncated, hintSuffix)
			return
		}
	}
	origLines := 0
	if strings.IndexByte(rendered, '\n') >= 0 {
		origLines = countRenderedLines(rendered)
	}
	footerLen := resultTruncationFooterMaxLen(res.resultOutputId, origLen, origLines, hintSuffix)
	truncBudget := avail - inlinePrefixSuffixLen - footerLen
	if truncBudget < 32 && len(res.Stdout) > 0 {
		if len(omittedNotice) <= envelopeRemain {
			b.WriteString(omittedNotice)
		}
		return
	}
	if truncBudget <= 0 {
		if len(omittedNotice) <= envelopeRemain {
			b.WriteString(omittedNotice)
		}
		return
	}
	var shown string
	if origLines > 1 {
		shown = snapHeadPrefix(rendered, truncBudget)
	} else {
		shown = trimUTF8Prefix(rendered, truncBudget)
	}
	shownLines := 0
	if origLines > 1 {
		shownLines = countRenderedLines(shown)
	}
	if b.Len() == 0 {
		b.Grow(inlinePrefixSuffixLen + len(shown) + footerLen)
	}
	b.WriteString("=> ")
	b.WriteString(shown)
	if !strings.HasSuffix(shown, "\n") {
		b.WriteByte('\n')
	}
	writeResultTruncationFooter(b, res.resultOutputId, len(shown), origLen, shownLines, origLines, hintSuffix)
}
