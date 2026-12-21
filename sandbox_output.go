package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

type cachedOutputEntry struct {
	full          string
	sessionID     string
	canonicalRoot string
}

type outputCache struct {
	mu    sync.Mutex
	cap   int
	order []string
	items map[string]cachedOutputEntry
}

func newOutputCache(capacity int) *outputCache {
	return &outputCache{
		cap:   capacity,
		items: make(map[string]cachedOutputEntry, capacity),
	}
}

func generateOutputID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	var buf [4 + 32]byte
	copy(buf[:4], "out_")
	hex.Encode(buf[4:], raw[:])
	return string(buf[:])
}

func (c *outputCache) put(full, sessionID, canonicalRoot string) string {
	id := generateOutputID()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, exists := c.items[id]; exists; _, exists = c.items[id] {
		id = generateOutputID()
	}
	c.items[id] = cachedOutputEntry{
		full:          full,
		sessionID:     sessionID,
		canonicalRoot: canonicalRoot,
	}
	c.order = append(c.order, id)
	for len(c.order) > c.cap {
		evict := c.order[0]
		c.order = c.order[1:]
		delete(c.items, evict)
	}
	return id
}

func (c *outputCache) get(id, sessionID, canonicalRoot string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.items[id]
	if !ok {
		return "", false
	}
	if entry.sessionID != sessionID || entry.canonicalRoot != canonicalRoot {
		return "", false
	}
	return entry.full, true
}

var globalOutputCache = newOutputCache(maxCachedOutputs)

type boundedBuffer struct {
	mu           sync.Mutex
	full         bytes.Buffer
	tail         []byte
	tailPos      int
	tailLen      int
	limit        int
	totalBytes   int
	fullOverflow bool
}

func trimUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func trimUTF8Suffix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func snapHeadPrefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	prefix := trimUTF8Prefix(s, maxBytes)
	if nl := strings.LastIndexByte(prefix, '\n'); nl >= 0 && nl+1 >= maxBytes*3/4 {
		return prefix[:nl+1]
	}
	return prefix
}

func snapTailSuffix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	suffix := trimUTF8Suffix(s, maxBytes)
	if nl := strings.IndexByte(suffix, '\n'); nl >= 0 && len(suffix)-(nl+1) >= maxBytes*3/5 {
		return suffix[nl+1:]
	}
	return suffix
}

func (b *boundedBuffer) WriteString(s string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.totalBytes += len(s)
	if !b.fullOverflow {
		remain := maxCacheBytes - b.full.Len()
		if len(s) <= remain {
			b.full.WriteString(s)
		} else {
			if remain > 0 {
				b.full.WriteString(trimUTF8Prefix(s, remain))
			}
			b.fullOverflow = true
		}
	}
	if b.fullOverflow && len(s) > 0 {
		if len(b.tail) < maxTailPreserveBytes {
			b.tail = make([]byte, maxTailPreserveBytes)
		}
		if len(s) >= maxTailPreserveBytes {
			copy(b.tail, s[len(s)-maxTailPreserveBytes:])
			b.tailPos = 0
			b.tailLen = maxTailPreserveBytes
		} else {
			n := copy(b.tail[b.tailPos:], s)
			if n < len(s) {
				copy(b.tail, s[n:])
			}
			b.tailPos = (b.tailPos + len(s)) % maxTailPreserveBytes
			b.tailLen = min(b.tailLen+len(s), maxTailPreserveBytes)
		}
	}
}

func (b *boundedBuffer) TotalBytes() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.totalBytes
}

const omittedMaxScanBytes = 256 * 1024

type omittedSummaryState struct {
	sections             []string
	decls                []string
	seen                 map[string]struct{}
	firstHighlightOffset int
	lastHighlightOffset  int
}

func newOmittedSummaryState() omittedSummaryState {
	return omittedSummaryState{
		firstHighlightOffset: -1,
		lastHighlightOffset:  -1,
	}
}

func (s *omittedSummaryState) addUnique(dst *[]string, limit int, item string, lineStart int) {
	if len(*dst) >= limit {
		return
	}
	item = strings.TrimSpace(item)
	if item == "" {
		return
	}
	if len(item) > 64 {
		item = strings.TrimSpace(trimUTF8Prefix(item, 61)) + "..."
	}
	if s.seen == nil {
		s.seen = make(map[string]struct{}, 12)
	}
	if _, dup := s.seen[item]; dup {
		return
	}
	s.seen[item] = struct{}{}
	*dst = append(*dst, item)
	if s.firstHighlightOffset < 0 {
		s.firstHighlightOffset = lineStart
	}
	if lineStart > s.lastHighlightOffset {
		s.lastHighlightOffset = lineStart
	}
}

func trimLeadingSpace(s string) string {
	i := 0
	for i < len(s) {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\v' || c == '\f' {
			i++
			continue
		}
		if c >= utf8.RuneSelf {
			return strings.TrimLeftFunc(s[i:], unicode.IsSpace)
		}
		break
	}
	return s[i:]
}

func matchDeclPrefix(cand string) int {
	switch cand[0] {
	case 'f':
		if strings.HasPrefix(cand, "func ") {
			return 5
		}
		if strings.HasPrefix(cand, "function ") {
			return 9
		}
	case 't':
		if strings.HasPrefix(cand, "type ") {
			return 5
		}
	case 'c':
		if strings.HasPrefix(cand, "class ") {
			return 6
		}
	case 'e':
		if strings.HasPrefix(cand, "export function ") {
			return 16
		}
		if strings.HasPrefix(cand, "export class ") {
			return 13
		}
	case 'd':
		if strings.HasPrefix(cand, "def ") {
			return 4
		}
	case 'p':
		if strings.HasPrefix(cand, "pub fn ") {
			return 7
		}
	case '.':
		if strings.HasPrefix(cand, ".method ") {
			return 8
		}
	}
	return 0
}

func (s *omittedSummaryState) scan(chunk string, baseOffset int) {
	if len(s.sections) >= 6 || chunk == "" {
		return
	}
	offset := baseOffset
	for len(chunk) > 0 {
		lineStart := offset
		var line string
		if nl := strings.IndexByte(chunk, '\n'); nl >= 0 {
			line = chunk[:nl]
			chunk = chunk[nl+1:]
			offset += nl + 1
		} else {
			line = chunk
			chunk = ""
			offset += len(line)
		}
		trimmed := trimLeadingSpace(line)
		if trimmed == "" {
			continue
		}
		switch trimmed[0] {
		case '=':
			if strings.HasPrefix(trimmed, "=== ") && trimLeadingSpace(trimmed[4:]) != "" {
				s.addUnique(&s.sections, 6, trimmed, lineStart)
				if len(s.sections) >= 6 {
					return
				}
				continue
			}
		case 'd':
			if strings.HasPrefix(trimmed, "diff --git ") && trimLeadingSpace(trimmed[11:]) != "" {
				s.addUnique(&s.sections, 6, trimmed, lineStart)
				if len(s.sections) >= 6 {
					return
				}
				continue
			}
		case '-':
			if strings.HasPrefix(trimmed, "--- ") && !strings.HasPrefix(trimmed, "--- a/") && !strings.HasPrefix(trimmed, "--- /dev/null") && trimLeadingSpace(trimmed[4:]) != "" {
				s.addUnique(&s.sections, 6, trimmed, lineStart)
				if len(s.sections) >= 6 {
					return
				}
				continue
			}
		}
		if len(s.sections) < 4 && len(s.decls) < 4 {
			// Strip optional 1-based line number prefix like "  210: "
			cand := trimmed
			if cand[0] >= '0' && cand[0] <= '9' {
				i := 1
				limit := min(len(cand), 8)
				for i < limit && cand[i] >= '0' && cand[i] <= '9' {
					i++
				}
				if i <= 7 && i+1 < len(cand) && cand[i] == ':' && cand[i+1] == ' ' {
					cand = trimLeadingSpace(cand[i+2:])
					if cand == "" {
						continue
					}
				}
			}
			if prefixLen := matchDeclPrefix(cand); prefixLen > 0 && trimLeadingSpace(cand[prefixLen:]) != "" {
				if idx := strings.IndexByte(cand, '{'); idx > 0 {
					cand = strings.TrimSpace(cand[:idx])
				}
				s.addUnique(&s.decls, 4, cand, lineStart)
			}
		}
	}
}

func (s *omittedSummaryState) highlights() []string {
	total := len(s.sections) + len(s.decls)
	if total == 0 {
		return nil
	}
	highlights := make([]string, 0, min(total, 6))
	highlights = append(highlights, s.sections...)
	for _, d := range s.decls {
		if len(highlights) >= 6 {
			break
		}
		highlights = append(highlights, d)
	}
	return highlights
}

func countOmittedLines(omitted string) int {
	if omitted == "" {
		return 0
	}
	lines := strings.Count(omitted, "\n")
	if !strings.HasSuffix(omitted, "\n") {
		lines++
	}
	return lines
}

func summarizeOmittedContent(omitted string) (int, []string, int) {
	if omitted == "" {
		return 0, nil, -1
	}
	lines := countOmittedLines(omitted)
	state := newOmittedSummaryState()
	scan := omitted
	if len(scan) > omittedMaxScanBytes {
		scan = scan[:omittedMaxScanBytes]
	}
	state.scan(scan, 0)
	return lines, state.highlights(), state.firstHighlightOffset
}

func formatOmittedMarker(omittedBytes int, omittedLines int, highlights []string, maxMarkerBytes int) string {
	var base string
	if omittedLines > 0 {
		base = fmt.Sprintf("... [%d bytes omitted (%d lines)] ...", omittedBytes, omittedLines)
	} else {
		base = fmt.Sprintf("... [%d bytes omitted] ...", omittedBytes)
	}
	if len(highlights) == 0 || maxMarkerBytes < len(base)+32 {
		return base
	}
	var b strings.Builder
	if omittedLines > 0 {
		fmt.Fprintf(&b, "... [%d bytes omitted (%d lines) | missed: ", omittedBytes, omittedLines)
	} else {
		fmt.Fprintf(&b, "... [%d bytes omitted | missed: ", omittedBytes)
	}
	added := 0
	for i, h := range highlights {
		sep := ""
		if added > 0 {
			sep = "; "
		}
		remNote := ""
		if rem := len(highlights) - i - 1; rem > 0 {
			remNote = fmt.Sprintf(" (+%d more)", rem)
		}
		if b.Len()+len(sep)+len(h)+len(remNote)+len("] ...") > maxMarkerBytes {
			if added > 0 {
				fmt.Fprintf(&b, " (+%d more)", len(highlights)-i)
			}
			break
		}
		b.WriteString(sep)
		b.WriteString(h)
		added++
	}
	if added == 0 {
		return base
	}
	b.WriteString("] ...")
	return b.String()
}

func (b *boundedBuffer) Render() (stdout string, truncated bool, totalBytes int, shownBytes int, nextOffset int, fullText string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	totalBytes = b.totalBytes
	fullStr := b.full.String()
	if totalBytes <= b.limit && !b.fullOverflow {
		return fullStr, false, totalBytes, totalBytes, 0, ""
	}
	// Preserve exact head-only truncation for small budgets (<512 bytes) where splitting makes no sense.
	if b.limit < 512 {
		head := snapHeadPrefix(fullStr, b.limit)
		return head, true, totalBytes, len(head), len(head), fullStr
	}

	// Head + tail preservation so trailing summaries/errors are never silently lost.
	tailBudget := min(max(b.limit/5, 200), 1500)
	maxMarkerBytes := 56
	if b.limit >= 1200 {
		maxMarkerBytes = 320
	}
	headBudget := b.limit - tailBudget - maxMarkerBytes - 2
	if headBudget < 200 {
		head := snapHeadPrefix(fullStr, b.limit)
		return head, true, totalBytes, len(head), len(head), fullStr
	}

	head := snapHeadPrefix(fullStr, headBudget)
	tailSource := fullStr
	if b.fullOverflow && b.tailLen > 0 {
		if b.tailLen < maxTailPreserveBytes || b.tailPos == 0 {
			tailSource = string(b.tail[:b.tailLen])
		} else {
			var tb strings.Builder
			tb.Grow(b.tailLen)
			tb.Write(b.tail[b.tailPos:])
			tb.Write(b.tail[:b.tailPos])
			tailSource = tb.String()
		}
	}
	tail := snapTailSuffix(tailSource, tailBudget)
	if !b.fullOverflow && len(head)+len(tail) >= len(fullStr) {
		headOnly := snapHeadPrefix(fullStr, b.limit)
		return headOnly, true, totalBytes, len(headOnly), len(headOnly), fullStr
	}

	omitted := max(totalBytes-len(head)-len(tail), 0)
	omittedLines := 0
	var highlights []string
	var summaryState omittedSummaryState
	var origOmitted string
	if !b.fullOverflow && len(head) < len(fullStr)-len(tail) {
		origOmitted = fullStr[len(head) : len(fullStr)-len(tail)]
		omittedLines = countOmittedLines(origOmitted)
		summaryState = newOmittedSummaryState()
		scan := origOmitted
		if len(scan) > omittedMaxScanBytes {
			scan = scan[:omittedMaxScanBytes]
		}
		summaryState.scan(scan, 0)
		highlights = summaryState.highlights()
	}
	marker := formatOmittedMarker(omitted, omittedLines, highlights, maxMarkerBytes)

	// Reclaim unused marker reserve back into headBudget when possible, staying strictly <= b.limit.
	if extra := maxMarkerBytes - len(marker); extra >= 64 && !b.fullOverflow {
		biggerHead := snapHeadPrefix(fullStr, headBudget+extra)
		if len(biggerHead) > len(head) && len(biggerHead)+len(tail) < len(fullStr) {
			reclaimed := fullStr[len(head):len(biggerHead)]
			head = biggerHead
			omitted = max(totalBytes-len(head)-len(tail), 0)
			reused := false
			if strings.HasSuffix(reclaimed, "\n") && (summaryState.firstHighlightOffset < 0 || summaryState.firstHighlightOffset >= len(reclaimed)) {
				if len(origOmitted) <= omittedMaxScanBytes {
					omittedLines -= strings.Count(reclaimed, "\n")
					reused = true
				} else if lastNL := strings.LastIndexByte(origOmitted[:omittedMaxScanBytes], '\n'); lastNL >= 0 {
					tailStart := lastNL + 1
					if tailStart >= len(reclaimed) && summaryState.lastHighlightOffset < tailStart {
						omittedLines -= strings.Count(reclaimed, "\n")
						if len(summaryState.sections) < 6 {
							tailEnd := min(len(origOmitted), len(reclaimed)+omittedMaxScanBytes)
							if tailEnd > tailStart {
								summaryState.scan(origOmitted[tailStart:tailEnd], tailStart)
								highlights = summaryState.highlights()
							}
						}
						reused = true
					}
				}
			}
			if !reused {
				omittedSlice := fullStr[len(head) : len(fullStr)-len(tail)]
				omittedLines, highlights, _ = summarizeOmittedContent(omittedSlice)
			}
			marker = formatOmittedMarker(omitted, omittedLines, highlights, min(maxMarkerBytes, b.limit-len(head)-len(tail)-2))
		}
	}

	headTrim := strings.TrimRight(head, "\n")
	tailTrim := strings.TrimLeft(tail, "\n")
	combined := fmt.Sprintf("%s\n%s\n%s", headTrim, marker, tailTrim)
	return combined, true, totalBytes, len(head) + len(tail), len(head), fullStr
}

func serveCachedOutput(req ExecRequest, cfg execConfig, canonicalRoot string, start time.Time) ExecResult {
	id := strings.TrimSpace(req.OutputId)
	full, ok := globalOutputCache.get(id, cfg.sessionID, canonicalRoot)
	if !ok {
		return ExecResult{
			Error:         fmt.Sprintf("outputId %q not found or expired (cache holds last %d truncated outputs)", req.OutputId, maxCachedOutputs),
			SessionId:     cfg.sessionID,
			DurationMs:    time.Since(start).Milliseconds(),
			maxOut:        cfg.maxOut,
			maxOutClamped: cfg.maxOutClamped,
			resolvedCwd:   canonicalRoot,
		}
	}
	offset := min(max(req.OutputOffset, 0), len(full))
	for offset < len(full) && !utf8.RuneStart(full[offset]) {
		offset++
	}
	rest := full[offset:]
	if len(rest) <= cfg.maxOut {
		return ExecResult{
			Stdout:        rest,
			Truncated:     false,
			TotalBytes:    len(full),
			ShownBytes:    len(rest),
			OutputId:      id,
			OutputOffset:  offset,
			SessionId:     cfg.sessionID,
			DurationMs:    time.Since(start).Milliseconds(),
			maxOut:        cfg.maxOut,
			maxOutClamped: cfg.maxOutClamped,
			resolvedCwd:   canonicalRoot,
		}
	}
	chunk := snapHeadPrefix(rest, cfg.maxOut)
	return ExecResult{
		Stdout:        chunk,
		Truncated:     true,
		TotalBytes:    len(full),
		ShownBytes:    len(chunk),
		OutputId:      id,
		OutputOffset:  offset,
		NextOffset:    offset + len(chunk),
		SessionId:     cfg.sessionID,
		DurationMs:    time.Since(start).Milliseconds(),
		maxOut:        cfg.maxOut,
		maxOutClamped: cfg.maxOutClamped,
		resolvedCwd:   canonicalRoot,
	}
}
