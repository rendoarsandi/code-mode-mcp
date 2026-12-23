package main

import (
	"bytes"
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

func (b *boundedBuffer) SetLimit(limit int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.limit = limit
}

const omittedMaxScanBytes = 256 * 1024

func summarizeOmittedContent(omitted string) (int, []string, int) {
	if omitted == "" {
		return 0, nil, -1
	}
	scan := omitted
	if len(scan) > omittedMaxScanBytes {
		scan = scan[:omittedMaxScanBytes]
	}
	lines := strings.Count(omitted, "\n")
	if !strings.HasSuffix(omitted, "\n") {
		lines++
	}

	var sections []string
	var decls []string
	firstHighlightOffset := -1
	seen := make(map[string]struct{}, 12)
	addUnique := func(dst *[]string, limit int, item string, lineStart int) {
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
		if _, dup := seen[item]; dup {
			return
		}
		seen[item] = struct{}{}
		*dst = append(*dst, item)
		if firstHighlightOffset < 0 {
			firstHighlightOffset = lineStart
		}
	}

	offset := 0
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
		if strings.HasPrefix(trimmed, "=== ") || strings.HasPrefix(trimmed, "diff --git ") {
			addUnique(&sections, 6, trimmed, lineStart)
			continue
		}
		if strings.HasPrefix(trimmed, "--- ") && !strings.HasPrefix(trimmed, "--- a/") && !strings.HasPrefix(trimmed, "--- /dev/null") {
			addUnique(&sections, 6, trimmed, lineStart)
			continue
		}
		if len(sections) < 4 && len(decls) < 4 {
			// Strip optional 1-based line number prefix like "  210: "
			cand := trimmed
			if colon := strings.Index(cand, ": "); colon > 0 && colon <= 7 {
				allDigits := true
				for i := range colon {
					if cand[i] < '0' || cand[i] > '9' {
						allDigits = false
						break
					}
				}
				if allDigits {
					cand = strings.TrimSpace(cand[colon+2:])
				}
			}
			if strings.HasPrefix(cand, "func ") ||
				strings.HasPrefix(cand, "type ") ||
				strings.HasPrefix(cand, "class ") ||
				strings.HasPrefix(cand, "function ") ||
				strings.HasPrefix(cand, "export function ") ||
				strings.HasPrefix(cand, "export class ") ||
				strings.HasPrefix(cand, "def ") ||
				strings.HasPrefix(cand, "pub fn ") ||
				strings.HasPrefix(cand, ".method ") {
				if idx := strings.IndexAny(cand, "{"); idx > 0 {
					cand = strings.TrimSpace(cand[:idx])
				}
				addUnique(&decls, 4, cand, lineStart)
			}
		}
	}

	highlights := make([]string, 0, 6)
	highlights = append(highlights, sections...)
	for _, d := range decls {
		if len(highlights) >= 6 {
			break
		}
		highlights = append(highlights, d)
	}
	return lines, highlights, firstHighlightOffset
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
	firstHighlightOffset := -1
	origOmittedLen := 0
	if !b.fullOverflow && len(head) < len(fullStr)-len(tail) {
		omittedSlice := fullStr[len(head) : len(fullStr)-len(tail)]
		origOmittedLen = len(omittedSlice)
		omittedLines, highlights, firstHighlightOffset = summarizeOmittedContent(omittedSlice)
	}
	marker := formatOmittedMarker(omitted, omittedLines, highlights, maxMarkerBytes)

	// Reclaim unused marker reserve back into headBudget when possible, staying strictly <= b.limit.
	if extra := maxMarkerBytes - len(marker); extra >= 64 && !b.fullOverflow {
		biggerHead := snapHeadPrefix(fullStr, headBudget+extra)
		if len(biggerHead) > len(head) && len(biggerHead)+len(tail) < len(fullStr) {
			reclaimed := fullStr[len(head):len(biggerHead)]
			head = biggerHead
			omitted = max(totalBytes-len(head)-len(tail), 0)
			if origOmittedLen <= omittedMaxScanBytes && strings.HasSuffix(reclaimed, "\n") && (firstHighlightOffset < 0 || firstHighlightOffset >= len(reclaimed)) {
				omittedLines -= strings.Count(reclaimed, "\n")
			} else {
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
	chunkLimit := cfg.maxOut
	reserve := truncatedStdoutFooterReserve(cfg.maxOutClamped, cfg.sessionID, canonicalRoot, false, false)
	if maxBudget := maxOutByteLimit - reserve; chunkLimit > maxBudget {
		chunkLimit = max(maxBudget, 512)
	}
	chunk := snapHeadPrefix(rest, chunkLimit)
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
