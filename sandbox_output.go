package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"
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
	if len(full) > maxCacheBytes {
		full = strings.Clone(trimUTF8Prefix(full, maxCacheBytes))
	}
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
	full         strings.Builder
	tail         []byte
	tailPos      int
	tailLen      int
	limit        int
	totalBytes   int
	fullOverflow bool
	rendered     bool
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
		if len(s) > 0 && remain > 0 && b.rendered && b.full.Len() > 0 {
			prev := b.full.String()
			b.full = strings.Builder{}
			b.full.Grow(min(len(prev)+len(s), maxCacheBytes))
			b.full.WriteString(prev)
			b.rendered = false
		}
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

func (b *boundedBuffer) SetLimit(limit int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.limit = limit
}

const omittedMaxScanBytes = 256 * 1024

type omittedSummary struct {
	lines                int
	sections             []string
	decls                []string
	seen                 map[string]struct{}
	firstHighlightOffset int
	lastHighlightOffset  int
}

func (s *omittedSummary) addUnique(dst *[]string, limit int, item string, lineStart int) {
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
	} else if _, dup := s.seen[item]; dup {
		return
	}
	s.seen[item] = struct{}{}
	*dst = append(*dst, item)
	if s.firstHighlightOffset < 0 {
		s.firstHighlightOffset = lineStart
	}
	s.lastHighlightOffset = lineStart
}

func (s *omittedSummary) scanWindow(scan string, baseOffset int) {
	if len(s.sections) >= 6 {
		return
	}
	offset := baseOffset
	for len(scan) > 0 {
		lineStart := offset
		var line string
		if nl := strings.IndexByte(scan, '\n'); nl >= 0 {
			line = scan[:nl]
			scan = scan[nl+1:]
			offset += nl + 1
		} else {
			line = scan
			scan = ""
			offset += len(line)
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		switch trimmed[0] {
		case '=':
			if strings.HasPrefix(trimmed, "=== ") {
				s.addUnique(&s.sections, 6, trimmed, lineStart)
				if len(s.sections) >= 6 {
					return
				}
				continue
			}
		case 'd':
			if strings.HasPrefix(trimmed, "diff --git ") {
				s.addUnique(&s.sections, 6, trimmed, lineStart)
				if len(s.sections) >= 6 {
					return
				}
				continue
			}
		case '-':
			if strings.HasPrefix(trimmed, "--- ") && !strings.HasPrefix(trimmed, "--- a/") && !strings.HasPrefix(trimmed, "--- /dev/null") {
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
				for i < len(cand) && i <= 7 && cand[i] >= '0' && cand[i] <= '9' {
					i++
				}
				if i <= 7 && i+1 < len(cand) && cand[i] == ':' && cand[i+1] == ' ' {
					cand = strings.TrimSpace(cand[i+2:])
					if cand == "" {
						continue
					}
				}
			}
			var isDecl bool
			switch cand[0] {
			case 'f':
				isDecl = strings.HasPrefix(cand, "func ") || strings.HasPrefix(cand, "function ")
			case 't':
				isDecl = strings.HasPrefix(cand, "type ")
			case 'c':
				isDecl = strings.HasPrefix(cand, "class ")
			case 'e':
				isDecl = strings.HasPrefix(cand, "export function ") || strings.HasPrefix(cand, "export class ")
			case 'd':
				isDecl = strings.HasPrefix(cand, "def ")
			case 'p':
				isDecl = strings.HasPrefix(cand, "pub fn ")
			case '.':
				isDecl = strings.HasPrefix(cand, ".method ")
			}
			if isDecl {
				if idx := strings.IndexByte(cand, '{'); idx > 0 {
					cand = strings.TrimSpace(cand[:idx])
				}
				s.addUnique(&s.decls, 4, cand, lineStart)
			}
		}
	}
}

func (s *omittedSummary) highlights() []string {
	if len(s.sections) == 0 && len(s.decls) == 0 {
		return nil
	}
	highlights := make([]string, 0, min(len(s.sections)+len(s.decls), 6))
	highlights = append(highlights, s.sections...)
	for _, d := range s.decls {
		if len(highlights) >= 6 {
			break
		}
		highlights = append(highlights, d)
	}
	return highlights
}

func newOmittedSummary(omitted string) omittedSummary {
	if omitted == "" {
		return omittedSummary{firstHighlightOffset: -1, lastHighlightOffset: -1}
	}
	scan := omitted
	if len(scan) > omittedMaxScanBytes {
		scan = scan[:omittedMaxScanBytes]
	}
	lines := strings.Count(omitted, "\n")
	if !strings.HasSuffix(omitted, "\n") {
		lines++
	}
	summary := omittedSummary{
		lines:                lines,
		firstHighlightOffset: -1,
		lastHighlightOffset:  -1,
	}
	summary.scanWindow(scan, 0)
	return summary
}

func summarizeOmittedContent(omitted string) (int, []string, int) {
	if omitted == "" {
		return 0, nil, -1
	}
	summary := newOmittedSummary(omitted)
	return summary.lines, summary.highlights(), summary.firstHighlightOffset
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
	b.rendered = true
	fullStr := b.full.String()
	if totalBytes <= b.limit && !b.fullOverflow {
		return fullStr, false, totalBytes, totalBytes, 0, ""
	}
	if !b.fullOverflow {
		if compacted, ok := compactPrettyJSONString(fullStr); ok {
			fullStr = compacted
			totalBytes = len(compacted)
			if totalBytes <= b.limit {
				return fullStr, false, totalBytes, totalBytes, 0, ""
			}
		}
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
	var summary omittedSummary
	summary.firstHighlightOffset = -1
	summary.lastHighlightOffset = -1
	var origOmitted string
	if !b.fullOverflow && len(head) < len(fullStr)-len(tail) {
		origOmitted = fullStr[len(head) : len(fullStr)-len(tail)]
		summary = newOmittedSummary(origOmitted)
		omittedLines = summary.lines
		highlights = summary.highlights()
	}
	marker := formatOmittedMarker(omitted, omittedLines, highlights, maxMarkerBytes)

	// Reclaim unused marker reserve back into headBudget when possible, staying strictly <= b.limit.
	if extra := maxMarkerBytes - len(marker); extra >= 64 && !b.fullOverflow {
		biggerHead := snapHeadPrefix(fullStr, headBudget+extra)
		if len(biggerHead) > len(head) && len(biggerHead)+len(tail) < len(fullStr) {
			reclaimed := fullStr[len(head):len(biggerHead)]
			head = biggerHead
			omitted = max(totalBytes-len(head)-len(tail), 0)
			if strings.HasSuffix(reclaimed, "\n") && (summary.firstHighlightOffset < 0 || summary.firstHighlightOffset >= len(reclaimed)) {
				summary.lines -= strings.Count(reclaimed, "\n")
				needFullRescan := false
				if len(origOmitted) > omittedMaxScanBytes && len(summary.sections) < 6 {
					windowStart := omittedMaxScanBytes
					windowEnd := min(len(origOmitted), omittedMaxScanBytes+len(reclaimed))
					if origOmitted[omittedMaxScanBytes-1] != '\n' {
						nl := strings.LastIndexByte(origOmitted[:omittedMaxScanBytes], '\n')
						windowStart = nl + 1
						if summary.lastHighlightOffset == windowStart {
							needFullRescan = true
						}
					}
					if !needFullRescan {
						summary.scanWindow(origOmitted[windowStart:windowEnd], windowStart)
						highlights = summary.highlights()
					}
				}
				if needFullRescan {
					omittedSlice := fullStr[len(head) : len(fullStr)-len(tail)]
					omittedLines, highlights, _ = summarizeOmittedContent(omittedSlice)
				} else {
					omittedLines = summary.lines
				}
			} else {
				omittedSlice := fullStr[len(head) : len(fullStr)-len(tail)]
				omittedLines, highlights, _ = summarizeOmittedContent(omittedSlice)
			}
			marker = formatOmittedMarker(omitted, omittedLines, highlights, min(maxMarkerBytes, b.limit-len(head)-len(tail)-2))
		}
	}

	headTrim := strings.TrimRight(head, "\n")
	tailTrim := strings.TrimLeft(tail, "\n")
	var combined strings.Builder
	combined.Grow(len(headTrim) + 1 + len(marker) + 1 + len(tailTrim))
	combined.WriteString(headTrim)
	combined.WriteByte('\n')
	combined.WriteString(marker)
	combined.WriteByte('\n')
	combined.WriteString(tailTrim)
	return combined.String(), true, totalBytes, len(head) + len(tail), len(head), fullStr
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
	durationMs := time.Since(start).Milliseconds()
	metaLen := len(formatExecMeta(ExecResult{
		SessionId:  cfg.sessionID,
		DurationMs: durationMs,
	}))
	nonTruncLen := metaLen
	if rest != "" {
		nonTruncLen += len(strings.TrimRight(rest, "\n")) + 1
	}
	if len(rest) <= cfg.maxOut && nonTruncLen <= maxOutByteLimit {
		return ExecResult{
			Stdout:        rest,
			Truncated:     false,
			TotalBytes:    len(full),
			ShownBytes:    len(rest),
			OutputId:      id,
			OutputOffset:  offset,
			SessionId:     cfg.sessionID,
			DurationMs:    durationMs,
			maxOut:        cfg.maxOut,
			maxOutClamped: cfg.maxOutClamped,
			resolvedCwd:   canonicalRoot,
		}
	}
	truncNoticeLen := stdoutTruncationNoticeMaxLen(len(full), cfg.maxOutClamped, cfg.sessionID, canonicalRoot)
	chunkLimit := min(cfg.maxOut, max(maxOutByteLimit-1-truncNoticeLen-metaLen, 1))
	chunk := snapHeadPrefix(rest, chunkLimit)
	if len(chunk) == 0 && len(rest) > 0 {
		_, size := utf8.DecodeRuneInString(rest)
		chunk = rest[:size]
	}
	return ExecResult{
		Stdout:        chunk,
		Truncated:     true,
		TotalBytes:    len(full),
		ShownBytes:    len(chunk),
		OutputId:      id,
		OutputOffset:  offset,
		NextOffset:    offset + len(chunk),
		SessionId:     cfg.sessionID,
		DurationMs:    durationMs,
		maxOut:        cfg.maxOut,
		maxOutClamped: cfg.maxOutClamped,
		resolvedCwd:   canonicalRoot,
	}
}
