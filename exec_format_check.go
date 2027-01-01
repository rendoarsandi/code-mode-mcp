package main

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dop251/goja"
)

type checkResultView struct {
	ok          bool
	code        int
	timedOut    bool
	totalLines  int
	matchCount  int
	matches     []string
	tail        []string
	durationMs  int
	outputId    string
	bytes       int
	hasOutputId bool
	cmd         string
}

type checkAllResultView struct {
	ok          bool
	total       int
	passedCount int
	failedCount int
	results     []checkResultView
}

func extractCheckResultMap(m map[string]any) (checkResultView, bool) {
	if m == nil || len(m) < 8 || len(m) > 11 {
		return checkResultView{}, false
	}
	var v checkResultView
	var hasOK, hasCode, hasTimedOut, hasTotalLines, hasMatchCount, hasMatches, hasTail, hasDuration bool
	var hasOutputId, hasBytes bool
	for k, raw := range m {
		switch k {
		case "ok":
			b, ok := raw.(bool)
			if !ok {
				return checkResultView{}, false
			}
			v.ok = b
			hasOK = true
		case "code":
			n, ok := extractExactIntFromAny(raw)
			if !ok {
				return checkResultView{}, false
			}
			v.code = n
			hasCode = true
		case "timedOut":
			b, ok := raw.(bool)
			if !ok {
				return checkResultView{}, false
			}
			v.timedOut = b
			hasTimedOut = true
		case "totalLines":
			n, ok := extractExactIntFromAny(raw)
			if !ok || n < 0 {
				return checkResultView{}, false
			}
			v.totalLines = n
			hasTotalLines = true
		case "matchCount":
			n, ok := extractExactIntFromAny(raw)
			if !ok || n < 0 {
				return checkResultView{}, false
			}
			v.matchCount = n
			hasMatchCount = true
		case "matches":
			lines, ok := extractExactStringSliceFromAny(raw)
			if !ok {
				return checkResultView{}, false
			}
			for _, l := range lines {
				if hasPlainTextNewline(l) {
					return checkResultView{}, false
				}
			}
			v.matches = lines
			hasMatches = true
		case "tail":
			lines, ok := extractExactStringSliceFromAny(raw)
			if !ok {
				return checkResultView{}, false
			}
			for _, l := range lines {
				if hasPlainTextNewline(l) {
					return checkResultView{}, false
				}
			}
			v.tail = lines
			hasTail = true
		case "durationMs":
			n, ok := extractExactIntFromAny(raw)
			if !ok || n < 0 {
				return checkResultView{}, false
			}
			v.durationMs = n
			hasDuration = true
		case "outputId":
			s, ok := raw.(string)
			if !ok || s == "" || hasPlainTextNewline(s) {
				return checkResultView{}, false
			}
			v.outputId = s
			hasOutputId = true
		case "bytes":
			n, ok := extractExactIntFromAny(raw)
			if !ok || n < 0 {
				return checkResultView{}, false
			}
			v.bytes = n
			hasBytes = true
		case "cmd":
			s, ok := raw.(string)
			if !ok || s == "" || hasPlainTextNewline(s) {
				return checkResultView{}, false
			}
			v.cmd = s
		default:
			return checkResultView{}, false
		}
	}
	if !hasOK || !hasCode || !hasTimedOut || !hasTotalLines || !hasMatchCount || !hasMatches || !hasTail || !hasDuration {
		return checkResultView{}, false
	}
	if hasOutputId != hasBytes {
		return checkResultView{}, false
	}
	v.hasOutputId = hasOutputId
	return v, true
}

func extractCheckAllResultMap(m map[string]any) (checkAllResultView, bool) {
	if m == nil || len(m) != 5 {
		return checkAllResultView{}, false
	}
	var v checkAllResultView
	var hasOK, hasTotal, hasPassed, hasFailed, hasResults bool
	for k, raw := range m {
		switch k {
		case "ok":
			b, ok := raw.(bool)
			if !ok {
				return checkAllResultView{}, false
			}
			v.ok = b
			hasOK = true
		case "total":
			n, ok := extractExactIntFromAny(raw)
			if !ok || n < 0 {
				return checkAllResultView{}, false
			}
			v.total = n
			hasTotal = true
		case "passedCount":
			n, ok := extractExactIntFromAny(raw)
			if !ok || n < 0 {
				return checkAllResultView{}, false
			}
			v.passedCount = n
			hasPassed = true
		case "failedCount":
			n, ok := extractExactIntFromAny(raw)
			if !ok || n < 0 {
				return checkAllResultView{}, false
			}
			v.failedCount = n
			hasFailed = true
		case "results":
			switch items := raw.(type) {
			case []any:
				res := make([]checkResultView, len(items))
				for i, elem := range items {
					cm, ok := elem.(map[string]any)
					if !ok {
						return checkAllResultView{}, false
					}
					chk, ok := extractCheckResultMap(cm)
					if !ok {
						return checkAllResultView{}, false
					}
					res[i] = chk
				}
				v.results = res
				hasResults = true
			case []map[string]any:
				res := make([]checkResultView, len(items))
				for i, cm := range items {
					chk, ok := extractCheckResultMap(cm)
					if !ok {
						return checkAllResultView{}, false
					}
					res[i] = chk
				}
				v.results = res
				hasResults = true
			default:
				return checkAllResultView{}, false
			}
		default:
			return checkAllResultView{}, false
		}
	}
	if !hasOK || !hasTotal || !hasPassed || !hasFailed || !hasResults {
		return checkAllResultView{}, false
	}
	if v.total != len(v.results) || v.passedCount+v.failedCount != v.total || v.ok != (v.failedCount == 0) {
		return checkAllResultView{}, false
	}
	actualPassed := 0
	for i := range v.results {
		if v.results[i].ok {
			actualPassed++
		}
	}
	if actualPassed != v.passedCount {
		return checkAllResultView{}, false
	}
	return v, true
}

// dedupeCheckTail removes lines from tail that are already shown in matches,
// using occurrence-aware multiplicity matching so repeated lines beyond the
// count shown in matches are preserved.
func dedupeCheckTail(matches, tail []string) (uniqueTail []string, omitted int) {
	if len(tail) == 0 {
		return nil, 0
	}
	if len(matches) == 0 {
		return tail, 0
	}
	counts := make(map[string]int, len(matches))
	for _, line := range matches {
		counts[line]++
	}
	for _, line := range tail {
		if counts[line] > 0 {
			counts[line]--
			omitted++
			continue
		}
		uniqueTail = append(uniqueTail, line)
	}
	return uniqueTail, omitted
}

func appendCheckHeaderFields(b *strings.Builder, chk checkResultView) {
	b.WriteString("ok=")
	b.WriteString(strconv.FormatBool(chk.ok))
	b.WriteString(" code=")
	appendInt(b, int64(chk.code))
	b.WriteString(" timedOut=")
	b.WriteString(strconv.FormatBool(chk.timedOut))
	b.WriteString(" totalLines=")
	appendInt(b, int64(chk.totalLines))
	b.WriteString(" matchCount=")
	appendInt(b, int64(chk.matchCount))
	b.WriteString(" durationMs=")
	appendInt(b, int64(chk.durationMs))
	if chk.hasOutputId {
		b.WriteString(" outputId=")
		b.WriteString(chk.outputId)
		b.WriteString(" bytes=")
		appendInt(b, int64(chk.bytes))
	}
	if chk.cmd != "" {
		b.WriteString(" cmd=")
		b.WriteString(chk.cmd)
	}
}

func formatCheckHeaderLine(chk checkResultView) string {
	var b strings.Builder
	b.Grow(96 + len(chk.outputId) + len(chk.cmd))
	appendCheckHeaderFields(&b, chk)
	return b.String()
}

func formatCheckAllItemHeaderLine(idx int, chk checkResultView) string {
	var b strings.Builder
	b.Grow(112 + len(chk.outputId) + len(chk.cmd))
	b.WriteByte('[')
	appendInt(&b, int64(idx+1))
	if chk.ok {
		b.WriteString("] PASS code=")
		appendInt(&b, int64(chk.code))
		b.WriteString(" totalLines=")
		appendInt(&b, int64(chk.totalLines))
		b.WriteString(" durationMs=")
		appendInt(&b, int64(chk.durationMs))
		if chk.hasOutputId {
			b.WriteString(" outputId=")
			b.WriteString(chk.outputId)
			b.WriteString(" bytes=")
			appendInt(&b, int64(chk.bytes))
		}
		if chk.cmd != "" {
			b.WriteString(" cmd=")
			b.WriteString(chk.cmd)
		}
		return b.String()
	}
	b.WriteString("] FAIL ")
	appendCheckHeaderFields(&b, chk)
	return b.String()
}

func appendCheckSections(b *strings.Builder, chk checkResultView) {
	if len(chk.matches) > 0 {
		b.WriteString("\n=== matches ===\n")
		for i, line := range chk.matches {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(line)
		}
	}
	uniqueTail, omitted := dedupeCheckTail(chk.matches, chk.tail)
	if len(uniqueTail) > 0 {
		b.WriteString("\n=== tail ===\n")
		if omitted > 0 {
			fmt.Fprintf(b, "(%d in matches omitted)\n", omitted)
		}
		for i, line := range uniqueTail {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(line)
		}
	} else if omitted > 0 {
		fmt.Fprintf(b, "\n(tail: all %d in matches)", omitted)
	}
}

func renderCheckResultFull(chk checkResultView) string {
	var b strings.Builder
	b.Grow(estimateCheckResultBytes(chk))
	appendCheckHeaderFields(&b, chk)
	appendCheckSections(&b, chk)
	return b.String()
}

func renderCheckAllItemFull(idx int, chk checkResultView) string {
	if chk.ok {
		return formatCheckAllItemHeaderLine(idx, chk)
	}
	var b strings.Builder
	b.Grow(estimateCheckResultBytes(chk) + 16)
	b.WriteString(formatCheckAllItemHeaderLine(idx, chk))
	appendCheckSections(&b, chk)
	return b.String()
}

func formatCheckAllSummaryHeader(ca checkAllResultView) string {
	var b strings.Builder
	b.Grow(64)
	b.WriteString("ok=")
	b.WriteString(strconv.FormatBool(ca.ok))
	b.WriteString(" passedCount=")
	appendInt(&b, int64(ca.passedCount))
	b.WriteString(" failedCount=")
	appendInt(&b, int64(ca.failedCount))
	b.WriteString(" total=")
	appendInt(&b, int64(ca.total))
	return b.String()
}

func renderCheckAllResultFull(ca checkAllResultView) string {
	var b strings.Builder
	b.Grow(estimateCheckAllResultBytes(ca))
	b.WriteString(formatCheckAllSummaryHeader(ca))
	for i, chk := range ca.results {
		b.WriteByte('\n')
		b.WriteString(renderCheckAllItemFull(i, chk))
	}
	return b.String()
}

func estimateCheckResultBytes(chk checkResultView) int {
	total := 80 + len(chk.outputId) + len(chk.cmd)
	if len(chk.matches) > 0 {
		total += 16
		for _, l := range chk.matches {
			total += len(l) + 1
		}
	}
	if len(chk.tail) > 0 {
		total += 48
		for _, l := range chk.tail {
			total += len(l) + 1
		}
	}
	return total
}

func estimateCheckAllResultBytes(ca checkAllResultView) int {
	total := 64
	for _, chk := range ca.results {
		if chk.ok {
			total += 80 + len(chk.outputId) + len(chk.cmd)
		} else {
			total += estimateCheckResultBytes(chk) + 16
		}
	}
	return total
}

// compactLinesSectionToBudget formats a header + line list (with optional note line)
// strictly within limit bytes, truncating cleanly on newline boundaries.
func compactLinesSectionToBudget(header, note string, lines []string, limit int) string {
	if limit <= 0 {
		return ""
	}
	var full strings.Builder
	full.WriteString(header)
	if note != "" {
		full.WriteString(note)
		full.WriteByte('\n')
	}
	for i, l := range lines {
		if i > 0 {
			full.WriteByte('\n')
		}
		full.WriteString(l)
	}
	if full.Len() <= limit {
		return full.String()
	}

	prefix := header
	if note != "" {
		prefix += note + "\n"
	}
	if len(prefix) >= limit {
		return trimPlainMultilineString(full.String(), limit)
	}

	// Calculate total bytes of all lines.
	totalLineBytes := 0
	for i, l := range lines {
		if i > 0 {
			totalLineBytes++
		}
		totalLineBytes += len(l)
	}

	// Reserve worst-case suffix length for "\n... (+N lines, +B bytes)".
	worstSuffix := fmt.Sprintf("\n... (+%d lines, +%d bytes)", len(lines), totalLineBytes)
	bodyBudget := limit - len(prefix) - len(worstSuffix)
	if bodyBudget <= 0 {
		return trimPlainMultilineString(full.String(), limit)
	}

	var b strings.Builder
	b.WriteString(prefix)
	usedBody := 0
	shownLines := 0
	for i, l := range lines {
		need := len(l)
		if i > 0 {
			need++ // '\n'
		}
		if usedBody+need > bodyBudget {
			break
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(l)
		usedBody += need
		shownLines++
	}
	if shownLines == 0 {
		return trimPlainMultilineString(full.String(), limit)
	}
	omittedLines := len(lines) - shownLines
	omittedBytes := max(totalLineBytes-usedBody, 1)
	fmt.Fprintf(&b, "\n... (+%d lines, +%d bytes)", omittedLines, omittedBytes)
	out := b.String()
	if len(out) > limit {
		return trimPlainMultilineString(full.String(), limit)
	}
	return out
}

func compactCheckResultWithHeaderForBudget(header string, chk checkResultView, budget int) (string, bool) {
	if budget < 48 || len(header) > budget {
		return "", false
	}
	var fullB strings.Builder
	fullB.WriteString(header)
	appendCheckSections(&fullB, chk)
	full := fullB.String()
	if len(full) <= budget {
		return full, true
	}

	uniqueTail, omitted := dedupeCheckTail(chk.matches, chk.tail)
	hasMatches := len(chk.matches) > 0
	hasUniqueTail := len(uniqueTail) > 0

	var tailNote string
	if !hasUniqueTail && omitted > 0 {
		tailNote = fmt.Sprintf("(tail: all %d in matches)", omitted)
	}
	var partialTailNote string
	if hasUniqueTail && omitted > 0 {
		partialTailNote = fmt.Sprintf("(%d in matches omitted)", omitted)
	}

	var out strings.Builder
	out.WriteString(header)
	rem := budget - len(header)

	switch {
	case hasMatches && hasUniqueTail:
		matchesFull := compactLinesSectionToBudget("=== matches ===\n", "", chk.matches, len(full)+1)
		tailFull := compactLinesSectionToBudget("=== tail ===\n", partialTailNote, uniqueTail, len(full)+1)
		// Need 2 separator newlines: before matches and before tail.
		avail := rem - 2
		if avail < 32 {
			// Only enough room for matches (or header).
			if rem > 16 {
				part := compactLinesSectionToBudget("=== matches ===\n", "", chk.matches, rem-1)
				if part != "" {
					out.WriteByte('\n')
					out.WriteString(part)
				}
			}
			break
		}
		var matchesPart, tailPart string
		half := avail / 2
		if len(matchesFull) <= half {
			matchesPart = matchesFull
			tailPart = compactLinesSectionToBudget("=== tail ===\n", partialTailNote, uniqueTail, avail-len(matchesPart))
		} else if len(tailFull) <= half {
			tailPart = tailFull
			matchesPart = compactLinesSectionToBudget("=== matches ===\n", "", chk.matches, avail-len(tailPart))
		} else {
			matchBudget := (avail * 2) / 3
			tailBudget := avail - matchBudget
			matchesPart = compactLinesSectionToBudget("=== matches ===\n", "", chk.matches, matchBudget)
			tailPart = compactLinesSectionToBudget("=== tail ===\n", partialTailNote, uniqueTail, tailBudget)
		}
		if matchesPart != "" {
			out.WriteByte('\n')
			out.WriteString(matchesPart)
		}
		if tailPart != "" {
			out.WriteByte('\n')
			out.WriteString(tailPart)
		}
	case hasMatches:
		noteBytes := 0
		if tailNote != "" && rem > len(tailNote)+24 {
			noteBytes = len(tailNote) + 1
		}
		matchLimit := rem - 1 - noteBytes
		if matchLimit > 0 {
			part := compactLinesSectionToBudget("=== matches ===\n", "", chk.matches, matchLimit)
			if part != "" {
				out.WriteByte('\n')
				out.WriteString(part)
			}
		}
		if noteBytes > 0 {
			out.WriteByte('\n')
			out.WriteString(tailNote)
		}
	case hasUniqueTail:
		if rem > 1 {
			part := compactLinesSectionToBudget("=== tail ===\n", partialTailNote, uniqueTail, rem-1)
			if part != "" {
				out.WriteByte('\n')
				out.WriteString(part)
			}
		}
	}

	res := out.String()
	if len(res) > budget || !utf8.ValidString(res) {
		return "", false
	}
	return res, true
}

func compactCheckResultForBudget(chk checkResultView, budget int) (string, bool) {
	return compactCheckResultWithHeaderForBudget(formatCheckHeaderLine(chk), chk, budget)
}

func compactCheckAllResultForBudget(ca checkAllResultView, budget int) (string, bool) {
	if budget < 48 {
		return "", false
	}
	header := formatCheckAllSummaryHeader(ca)
	if len(header) > budget {
		return "", false
	}
	full := renderCheckAllResultFull(ca)
	if len(full) <= budget {
		return full, true
	}

	n := len(ca.results)
	if n == 0 {
		return header, true
	}

	// Reserve space for header + n newlines separating blocks.
	avail := budget - len(header) - n
	if avail < n*16 {
		return "", false
	}

	type blockEntry struct {
		idx         int
		fullText    string
		naturalSize int
	}
	blocks := make([]blockEntry, n)
	for i, chk := range ca.results {
		ft := renderCheckAllItemFull(i, chk)
		blocks[i] = blockEntry{
			idx:         i,
			fullText:    ft,
			naturalSize: len(ft),
		}
	}

	order := make([]int, n)
	for i := range n {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		if blocks[a].naturalSize != blocks[b].naturalSize {
			return blocks[a].naturalSize - blocks[b].naturalSize
		}
		return a - b
	})

	rendered := make([]string, n)
	rem := avail
	left := n
	oversized := make([]int, 0, n)
	for _, idx := range order {
		fairShare := rem / left
		if blocks[idx].naturalSize <= fairShare {
			rendered[idx] = blocks[idx].fullText
			rem -= blocks[idx].naturalSize
			left--
			continue
		}
		oversized = append(oversized, idx)
	}

	for j, idx := range oversized {
		share := rem / (len(oversized) - j)
		chk := ca.results[idx]
		itemHdr := formatCheckAllItemHeaderLine(idx, chk)
		var part string
		if !chk.ok {
			if compacted, ok := compactCheckResultWithHeaderForBudget(itemHdr, chk, share); ok {
				part = compacted
			} else {
				part = trimPlainMultilineString(blocks[idx].fullText, share)
			}
		} else {
			part = trimPlainMultilineString(blocks[idx].fullText, share)
		}
		rendered[idx] = part
		rem -= len(part)
	}

	var b strings.Builder
	b.Grow(budget)
	b.WriteString(header)
	for _, part := range rendered {
		b.WriteByte('\n')
		b.WriteString(part)
	}
	out := b.String()
	if len(out) > budget || !utf8.ValidString(out) {
		return "", false
	}
	return out, true
}

type shellResultView struct {
	ok         bool
	code       int
	stdout     string
	stderr     string
	timedOut   bool
	durationMs int
}

func extractShellResultMap(m map[string]any) (shellResultView, bool) {
	if m == nil || len(m) != 6 {
		return shellResultView{}, false
	}
	var v shellResultView
	var hasOK, hasCode, hasStdout, hasStderr, hasTimedOut, hasDuration bool
	for k, raw := range m {
		switch k {
		case "ok":
			b, ok := raw.(bool)
			if !ok {
				return shellResultView{}, false
			}
			v.ok = b
			hasOK = true
		case "code":
			n, ok := extractExactIntFromAny(raw)
			if !ok {
				return shellResultView{}, false
			}
			v.code = n
			hasCode = true
		case "stdout":
			s, ok := raw.(string)
			if !ok {
				return shellResultView{}, false
			}
			v.stdout = s
			hasStdout = true
		case "stderr":
			s, ok := raw.(string)
			if !ok {
				return shellResultView{}, false
			}
			v.stderr = s
			hasStderr = true
		case "timedOut":
			b, ok := raw.(bool)
			if !ok {
				return shellResultView{}, false
			}
			v.timedOut = b
			hasTimedOut = true
		case "durationMs":
			n, ok := extractExactIntFromAny(raw)
			if !ok || n < 0 {
				return shellResultView{}, false
			}
			v.durationMs = n
			hasDuration = true
		default:
			return shellResultView{}, false
		}
	}
	if !hasOK || !hasCode || !hasStdout || !hasStderr || !hasTimedOut || !hasDuration {
		return shellResultView{}, false
	}
	if v.ok != (v.code == 0 && !v.timedOut) {
		return shellResultView{}, false
	}
	return v, true
}

func exportGojaValueSafe(v goja.Value) (val any, ok bool) {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil, false
	}
	defer func() {
		if recover() != nil {
			val = nil
			ok = false
		}
	}()
	return v.Export(), true
}

func extractShellResultSlice(v any) ([]shellResultView, bool) {
	if v == nil {
		return nil, false
	}
	switch s := v.(type) {
	case []map[string]any:
		if len(s) == 0 {
			return nil, false
		}
		for _, m := range s {
			if _, ok := extractShellResultMap(m); !ok {
				return nil, false
			}
		}
		out := make([]shellResultView, len(s))
		for i, m := range s {
			item, _ := extractShellResultMap(m)
			out[i] = item
		}
		return out, true
	case []goja.Value:
		if len(s) == 0 {
			return nil, false
		}
		var out []shellResultView
		for i, elem := range s {
			exported, ok := exportGojaValueSafe(elem)
			if !ok {
				return nil, false
			}
			m, ok := exported.(map[string]any)
			if !ok {
				return nil, false
			}
			item, ok := extractShellResultMap(m)
			if !ok {
				return nil, false
			}
			if i == 0 {
				out = make([]shellResultView, len(s))
			}
			out[i] = item
		}
		return out, true
	case []any:
		if len(s) == 0 {
			return nil, false
		}
		var out []shellResultView
		for i, elem := range s {
			var m map[string]any
			switch x := elem.(type) {
			case map[string]any:
				m = x
			case goja.Value:
				exported, ok := exportGojaValueSafe(x)
				if !ok {
					return nil, false
				}
				em, ok := exported.(map[string]any)
				if !ok {
					return nil, false
				}
				m = em
			default:
				return nil, false
			}
			item, ok := extractShellResultMap(m)
			if !ok {
				return nil, false
			}
			if i == 0 {
				out = make([]shellResultView, len(s))
			}
			out[i] = item
		}
		return out, true
	default:
		return nil, false
	}
}

func formatShellResultHeaderLine(idx int, r shellResultView) string {
	var b strings.Builder
	b.Grow(48)
	if idx >= 0 {
		b.WriteByte('[')
		appendInt(&b, int64(idx+1))
		if r.ok {
			b.WriteString("] PASS code=")
		} else {
			b.WriteString("] FAIL code=")
		}
	} else if r.ok {
		b.WriteString("PASS code=")
	} else {
		b.WriteString("FAIL code=")
	}
	appendInt(&b, int64(r.code))
	if r.timedOut {
		b.WriteString(" timedOut=true")
	}
	b.WriteString(" durationMs=")
	appendInt(&b, int64(r.durationMs))
	return b.String()
}

func renderShellResultItemFull(idx int, r shellResultView) string {
	hdr := formatShellResultHeaderLine(idx, r)
	trimmedOut := strings.TrimRight(r.stdout, "\n")
	trimmedErr := strings.TrimRight(r.stderr, "\n")
	if trimmedOut == "" && r.stderr == "" {
		return hdr
	}
	var b strings.Builder
	extra := 0
	if trimmedOut != "" {
		extra += 1 + len(trimmedOut)
	}
	if r.stderr != "" {
		extra += len("\n[stderr]")
		if trimmedErr != "" {
			extra += 1 + len(trimmedErr)
		}
	}
	b.Grow(len(hdr) + extra)
	b.WriteString(hdr)
	if trimmedOut != "" {
		b.WriteByte('\n')
		b.WriteString(trimmedOut)
	}
	if r.stderr != "" {
		b.WriteString("\n[stderr]")
		if trimmedErr != "" {
			b.WriteByte('\n')
			b.WriteString(trimmedErr)
		}
	}
	return b.String()
}

func estimateShellResultSliceBytes(items []shellResultView) int {
	if len(items) == 0 {
		return 0
	}
	total := len(items) - 1
	for _, r := range items {
		total += 36 + len(r.stdout)
		if r.stderr != "" {
			total += 10 + len(r.stderr)
		}
	}
	return total
}

func renderShellResultSliceFull(items []shellResultView) string {
	if len(items) == 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(estimateShellResultSliceBytes(items))
	for i, r := range items {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(renderShellResultItemFull(i, r))
	}
	return b.String()
}

func compactShellResultItemToBudget(idx int, r shellResultView, share int) string {
	hdr := formatShellResultHeaderLine(idx, r)
	if share <= len(hdr) {
		return trimUTF8Prefix(hdr, max(share, 0))
	}
	trimmedOut := strings.TrimRight(r.stdout, "\n")
	trimmedErr := strings.TrimRight(r.stderr, "\n")
	hasOut := trimmedOut != ""
	hasErr := r.stderr != ""
	if !hasOut && !hasErr {
		return hdr
	}

	bodyLimit := share - len(hdr) - 1
	if bodyLimit <= 0 {
		return hdr
	}

	if hasOut && hasErr {
		errBlock := "[stderr]"
		if trimmedErr != "" {
			errBlock = "[stderr]\n" + trimmedErr
		}
		if len(trimmedOut)+1+len(errBlock) <= bodyLimit {
			return hdr + "\n" + trimmedOut + "\n" + errBlock
		}
		avail := bodyLimit - 1
		if avail >= 32 {
			half := avail / 2
			var outPart, errPart string
			if len(errBlock) <= half {
				errPart = errBlock
				outPart = trimPlainMultilineString(trimmedOut, avail-len(errPart))
			} else if len(trimmedOut) <= half {
				outPart = trimmedOut
				errPart = trimPlainMultilineString(errBlock, avail-len(outPart))
			} else {
				outBudget := (avail * 2) / 3
				errBudget := avail - outBudget
				outPart = trimPlainMultilineString(trimmedOut, outBudget)
				errPart = trimPlainMultilineString(errBlock, errBudget)
			}
			res := hdr + "\n" + outPart + "\n" + errPart
			if len(res) <= share {
				return res
			}
		}
		return hdr + "\n" + trimPlainMultilineString(trimmedOut+"\n"+errBlock, bodyLimit)
	}

	if hasOut {
		return hdr + "\n" + trimPlainMultilineString(trimmedOut, bodyLimit)
	}
	errBlock := "[stderr]"
	if trimmedErr != "" {
		errBlock = "[stderr]\n" + trimmedErr
	}
	return hdr + "\n" + trimPlainMultilineString(errBlock, bodyLimit)
}

func compactShellResultSliceForBudget(items []shellResultView, budget int) (string, int, bool, bool) {
	n := len(items)
	if n == 0 || budget < 48 {
		return "", 0, false, false
	}

	const minUsefulBody = 64
	fullTexts := make([]string, n)
	hdrLens := make([]int, n)
	totalFull := max(n-1, 0)
	minNeededAll := max(n-1, 0)
	for i, r := range items {
		ft := renderShellResultItemFull(i, r)
		hl := len(formatShellResultHeaderLine(i, r))
		fullTexts[i] = ft
		hdrLens[i] = hl
		totalFull += len(ft)
		itemMin := len(ft)
		if len(ft) > hl {
			itemMin = min(len(ft), hl+1+minUsefulBody)
		}
		minNeededAll += itemMin
	}
	if totalFull <= budget {
		return strings.Join(fullTexts, "\n"), n, false, true
	}

	keepCount := n
	if minNeededAll > budget && n > 1 {
		markerReserve := len(fmt.Sprintf("\n... (+%d more items)", n))
		availSelect := budget - markerReserve
		if availSelect < 32 {
			return "", 0, false, false
		}
		used := 0
		keepCount = 0
		for i := range n {
			sep := 0
			if keepCount > 0 {
				sep = 1
			}
			itemMin := len(fullTexts[i])
			if len(fullTexts[i]) > hdrLens[i] {
				itemMin = min(len(fullTexts[i]), hdrLens[i]+1+minUsefulBody)
			}
			if keepCount > 0 && used+sep+itemMin > availSelect {
				break
			}
			used += sep + itemMin
			keepCount++
		}
		if keepCount == 0 {
			return "", 0, false, false
		}
	}

	omitted := n - keepCount
	omittedMarker := ""
	if omitted > 0 {
		omittedMarker = fmt.Sprintf("\n... (+%d more items)", omitted)
	}

	avail := budget - len(omittedMarker) - max(keepCount-1, 0)
	if avail < keepCount*16 {
		return "", 0, false, false
	}

	order := make([]int, keepCount)
	for i := range keepCount {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		if len(fullTexts[a]) != len(fullTexts[b]) {
			return len(fullTexts[a]) - len(fullTexts[b])
		}
		return a - b
	})

	rendered := make([]string, keepCount)
	rem := avail
	left := keepCount
	oversized := make([]int, 0, keepCount)
	for _, idx := range order {
		fairShare := rem / left
		if len(fullTexts[idx]) <= fairShare {
			rendered[idx] = fullTexts[idx]
			rem -= len(fullTexts[idx])
			left--
			continue
		}
		oversized = append(oversized, idx)
	}

	itemTruncated := false
	for j, idx := range oversized {
		share := rem / (len(oversized) - j)
		part := compactShellResultItemToBudget(idx, items[idx], share)
		if len(part) < len(fullTexts[idx]) {
			itemTruncated = true
		}
		rendered[idx] = part
		rem -= len(part)
	}

	out := strings.Join(rendered, "\n") + omittedMarker
	if len(out) > budget || !utf8.ValidString(out) {
		return "", 0, false, false
	}
	return out, keepCount, itemTruncated, true
}

func validateJobSummary(j JobSummary) bool {
	if j.ID < 0 || j.ElapsedMs < 0 || j.Bytes < 0 {
		return false
	}
	if hasPlainTextNewline(j.Cmd) {
		return false
	}
	if j.Running && j.Code != 0 {
		return false
	}
	return true
}

func extractJobSummaryMap(m map[string]any) (JobSummary, bool) {
	if m == nil || len(m) < 6 || len(m) > 7 {
		return JobSummary{}, false
	}
	var v JobSummary
	var hasID, hasCmd, hasRunning, hasCode, hasElapsed, hasBytes bool
	for k, raw := range m {
		switch k {
		case "id":
			n, ok := extractExactIntFromAny(raw)
			if !ok || n < 0 {
				return JobSummary{}, false
			}
			v.ID = n
			hasID = true
		case "cmd":
			s, ok := raw.(string)
			if !ok || hasPlainTextNewline(s) {
				return JobSummary{}, false
			}
			v.Cmd = s
			hasCmd = true
		case "running":
			b, ok := raw.(bool)
			if !ok {
				return JobSummary{}, false
			}
			v.Running = b
			hasRunning = true
		case "code":
			n, ok := extractExactIntFromAny(raw)
			if !ok {
				return JobSummary{}, false
			}
			v.Code = n
			hasCode = true
		case "elapsedMs":
			n, ok := extractExactIntFromAny(raw)
			if !ok || n < 0 {
				return JobSummary{}, false
			}
			v.ElapsedMs = int64(n)
			hasElapsed = true
		case "bytes":
			n, ok := extractExactIntFromAny(raw)
			if !ok || n < 0 {
				return JobSummary{}, false
			}
			v.Bytes = n
			hasBytes = true
		case "tail":
			s, ok := raw.(string)
			if !ok {
				return JobSummary{}, false
			}
			v.Tail = s
		default:
			return JobSummary{}, false
		}
	}
	if !hasID || !hasCmd || !hasRunning || !hasCode || !hasElapsed || !hasBytes {
		return JobSummary{}, false
	}
	if !validateJobSummary(v) {
		return JobSummary{}, false
	}
	return v, true
}

func extractJobSummarySlice(v any) ([]JobSummary, bool) {
	if v == nil {
		return nil, false
	}
	switch s := v.(type) {
	case []JobSummary:
		if len(s) == 0 {
			return nil, false
		}
		for i := range s {
			if !validateJobSummary(s[i]) {
				return nil, false
			}
		}
		return s, true
	case []*JobSummary:
		if len(s) == 0 {
			return nil, false
		}
		for _, j := range s {
			if j == nil || !validateJobSummary(*j) {
				return nil, false
			}
		}
		out := make([]JobSummary, len(s))
		for i, j := range s {
			out[i] = *j
		}
		return out, true
	case []map[string]any:
		if len(s) == 0 {
			return nil, false
		}
		for _, m := range s {
			if _, ok := extractJobSummaryMap(m); !ok {
				return nil, false
			}
		}
		out := make([]JobSummary, len(s))
		for i, m := range s {
			item, _ := extractJobSummaryMap(m)
			out[i] = item
		}
		return out, true
	case []any:
		if len(s) == 0 {
			return nil, false
		}
		for _, elem := range s {
			switch x := elem.(type) {
			case JobSummary:
				if !validateJobSummary(x) {
					return nil, false
				}
			case *JobSummary:
				if x == nil || !validateJobSummary(*x) {
					return nil, false
				}
			case map[string]any:
				if _, ok := extractJobSummaryMap(x); !ok {
					return nil, false
				}
			default:
				return nil, false
			}
		}
		out := make([]JobSummary, len(s))
		for i, elem := range s {
			switch x := elem.(type) {
			case JobSummary:
				out[i] = x
			case *JobSummary:
				out[i] = *x
			case map[string]any:
				item, _ := extractJobSummaryMap(x)
				out[i] = item
			}
		}
		return out, true
	default:
		return nil, false
	}
}

func formatJobSummaryHeaderLine(j JobSummary) string {
	var b strings.Builder
	b.Grow(64 + len(j.Cmd))
	b.WriteString("[#")
	appendInt(&b, int64(j.ID))
	if j.Running {
		b.WriteString("] running elapsedMs=")
	} else {
		b.WriteString("] exit=")
		appendInt(&b, int64(j.Code))
		b.WriteString(" elapsedMs=")
	}
	appendInt(&b, j.ElapsedMs)
	b.WriteString(" bytes=")
	appendInt(&b, int64(j.Bytes))
	b.WriteString(" cmd=")
	b.WriteString(j.Cmd)
	return b.String()
}

func renderJobSummaryItemFull(j JobSummary) string {
	hdr := formatJobSummaryHeaderLine(j)
	trimmedTail := strings.TrimRight(j.Tail, "\n")
	if trimmedTail == "" {
		return hdr
	}
	var b strings.Builder
	b.Grow(len(hdr) + 1 + len(trimmedTail))
	b.WriteString(hdr)
	b.WriteByte('\n')
	b.WriteString(trimmedTail)
	return b.String()
}

func estimateJobSummarySliceBytes(items []JobSummary) int {
	if len(items) == 0 {
		return 0
	}
	total := len(items) - 1
	for _, j := range items {
		total += 48 + len(j.Cmd)
		if j.Tail != "" {
			total += 1 + len(j.Tail)
		}
	}
	return total
}

func renderJobSummarySliceFull(items []JobSummary) string {
	if len(items) == 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(estimateJobSummarySliceBytes(items))
	for i, j := range items {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(renderJobSummaryItemFull(j))
	}
	return b.String()
}

func compactJobSummarySliceForBudget(items []JobSummary, budget int) (string, int, bool, bool) {
	n := len(items)
	if n == 0 || budget < 48 {
		return "", 0, false, false
	}

	const minUsefulBody = 64
	fullTexts := make([]string, n)
	hdrs := make([]string, n)
	totalFull := max(n-1, 0)
	minNeededAll := max(n-1, 0)
	for i, j := range items {
		hdr := formatJobSummaryHeaderLine(j)
		ft := renderJobSummaryItemFull(j)
		hdrs[i] = hdr
		fullTexts[i] = ft
		totalFull += len(ft)
		itemMin := len(ft)
		if len(ft) > len(hdr) {
			itemMin = min(len(ft), len(hdr)+1+minUsefulBody)
		}
		minNeededAll += itemMin
	}
	if totalFull <= budget {
		return strings.Join(fullTexts, "\n"), n, false, true
	}

	keepCount := n
	if minNeededAll > budget && n > 1 {
		markerReserve := len(fmt.Sprintf("\n... (+%d more items)", n))
		availSelect := budget - markerReserve
		if availSelect < 32 {
			return "", 0, false, false
		}
		used := 0
		keepCount = 0
		for i := range n {
			sep := 0
			if keepCount > 0 {
				sep = 1
			}
			itemMin := len(fullTexts[i])
			if len(fullTexts[i]) > len(hdrs[i]) {
				itemMin = min(len(fullTexts[i]), len(hdrs[i])+1+minUsefulBody)
			}
			if keepCount > 0 && used+sep+itemMin > availSelect {
				break
			}
			used += sep + itemMin
			keepCount++
		}
		if keepCount == 0 {
			return "", 0, false, false
		}
	}

	omitted := n - keepCount
	omittedMarker := ""
	if omitted > 0 {
		omittedMarker = fmt.Sprintf("\n... (+%d more items)", omitted)
	}

	avail := budget - len(omittedMarker) - max(keepCount-1, 0)
	if avail < keepCount*16 {
		return "", 0, false, false
	}

	order := make([]int, keepCount)
	for i := range keepCount {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		if len(fullTexts[a]) != len(fullTexts[b]) {
			return len(fullTexts[a]) - len(fullTexts[b])
		}
		return a - b
	})

	rendered := make([]string, keepCount)
	rem := avail
	left := keepCount
	oversized := make([]int, 0, keepCount)
	for _, idx := range order {
		fairShare := rem / left
		if len(fullTexts[idx]) <= fairShare {
			rendered[idx] = fullTexts[idx]
			rem -= len(fullTexts[idx])
			left--
			continue
		}
		oversized = append(oversized, idx)
	}

	itemTruncated := false
	for j, idx := range oversized {
		share := rem / (len(oversized) - j)
		hdr := hdrs[idx]
		var part string
		if len(fullTexts[idx]) > len(hdr) && share > len(hdr)+1 {
			part = hdr + "\n" + trimPlainMultilineString(strings.TrimRight(items[idx].Tail, "\n"), share-len(hdr)-1)
		} else {
			part = trimUTF8Prefix(hdr, max(share, 0))
		}
		if len(part) < len(fullTexts[idx]) {
			itemTruncated = true
		}
		rendered[idx] = part
		rem -= len(part)
	}

	out := strings.Join(rendered, "\n") + omittedMarker
	if len(out) > budget || !utf8.ValidString(out) {
		return "", 0, false, false
	}
	return out, keepCount, itemTruncated, true
}
