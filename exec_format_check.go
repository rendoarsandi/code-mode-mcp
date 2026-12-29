package main

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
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
	case tailNote != "":
		if rem >= len(tailNote)+1 {
			out.WriteByte('\n')
			out.WriteString(tailNote)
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
