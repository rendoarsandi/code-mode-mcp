package main

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

const maxCompactObjectDepth = 3

// compactInlineObjectForBudget builds a valid JSON representation of a multi-key map
// that fits within budget bytes while preserving every top-level key and full small
// values, trimming only oversized nested arrays, strings, or objects.
func compactInlineObjectForBudget(m map[string]any, budget int) (string, bool) {
	if len(m) < 2 || budget < 64 {
		return "", false
	}
	return compactInlineObjectDepth(m, budget, 0)
}

func compactInlineObjectDepth(m map[string]any, budget, depth int) (string, bool) {
	if len(m) == 0 || budget < 8 {
		return "", false
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	keyPrefixes := make([]string, len(keys))
	wrapperBytes := 2 // '{' + '}'
	if len(keys) > 1 {
		wrapperBytes += len(keys) - 1 // ',' separators
	}
	for i, k := range keys {
		kp := marshalCompactNoEscape(k) + ":"
		keyPrefixes[i] = kp
		wrapperBytes += len(kp)
	}
	availVals := budget - wrapperBytes
	if availVals < len(keys)*5 {
		return "", false
	}

	type fieldEntry struct {
		idx         int
		naturalSize int
		naturalJSON string
		hasNatural  bool
	}
	entries := make([]fieldEntry, len(keys))
	for i, k := range keys {
		v := m[k]
		minSize := estimateMinJSONSize(v)
		if minSize > availVals {
			entries[i] = fieldEntry{idx: i, naturalSize: minSize}
			continue
		}
		enc, ok := marshalCompactNoEscapeBounded(v, availVals)
		if !ok {
			entries[i] = fieldEntry{idx: i, naturalSize: max(minSize, availVals+1)}
			continue
		}
		entries[i] = fieldEntry{
			idx:         i,
			naturalSize: len(enc),
			naturalJSON: enc,
			hasNatural:  true,
		}
	}

	// Water-filling allocation: small fields keep their exact full JSON,
	// while remaining budget is distributed fairly across oversized fields.
	order := make([]int, len(keys))
	for i := range keys {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		if entries[a].naturalSize != entries[b].naturalSize {
			return entries[a].naturalSize - entries[b].naturalSize
		}
		return a - b
	})

	renderedVals := make([]string, len(keys))
	rem := availVals
	left := len(keys)
	oversized := make([]int, 0, len(keys))
	for _, idx := range order {
		fairShare := rem / left
		if entries[idx].hasNatural && entries[idx].naturalSize <= fairShare {
			renderedVals[idx] = entries[idx].naturalJSON
			rem -= entries[idx].naturalSize
			left--
		} else {
			oversized = append(oversized, idx)
		}
	}

	if len(oversized) > 0 {
		// Compact smaller oversized fields first so any unused budget rolls over to larger ones.
		remLeft := len(oversized)
		for _, idx := range oversized {
			share := rem / remLeft
			comp := compactJSONValueToBudget(m[keys[idx]], share, depth+1)
			renderedVals[idx] = comp
			rem -= len(comp)
			remLeft--
		}
	}

	var b strings.Builder
	b.Grow(budget)
	b.WriteByte('{')
	for i := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(keyPrefixes[i])
		b.WriteString(renderedVals[i])
	}
	b.WriteByte('}')
	out := b.String()
	if len(out) > budget {
		return "", false
	}
	return out, true
}

func compactJSONValueToBudget(v any, limit, depth int) string {
	if limit < 5 {
		return `"..."`
	}
	switch x := v.(type) {
	case string:
		return compactJSONStringToBudget(x, limit)
	case map[string]any:
		if depth < maxCompactObjectDepth {
			if out, ok := compactInlineObjectDepth(x, limit, depth); ok {
				return out
			}
		}
		summary := marshalCompactNoEscape(fmt.Sprintf("{%d keys}", len(x)))
		if len(summary) <= limit {
			return summary
		}
		return `"..."`
	case []any:
		return compactJSONAnySliceToBudget(x, limit, depth)
	case []map[string]any:
		return compactJSONMapSliceToBudget(x, limit, depth)
	}
	rv := reflect.ValueOf(v)
	if rv.IsValid() && rv.Kind() == reflect.Slice {
		return compactJSONSliceToBudget(rv, limit, depth)
	}
	enc := marshalCompactNoEscape(v)
	if len(enc) <= limit {
		return enc
	}
	summary := marshalCompactNoEscape(fmt.Sprintf("... (%d bytes)", len(enc)))
	if len(summary) <= limit {
		return summary
	}
	return `"..."`
}

func compactJSONStringToBudget(s string, limit int) string {
	if len(s) <= limit-2 {
		if enc := marshalCompactNoEscape(s); len(enc) <= limit {
			return enc
		}
	}
	if limit < 12 {
		return `"..."`
	}
	// Reserve room for JSON quotes and suffix "... (+N bytes)".
	suffixReserve := len("... (+ bytes)") + decimalLen(len(s))
	rawBudget := max(limit-2-suffixReserve, 0)
	for range 6 {
		kept := trimUTF8Prefix(s, rawBudget)
		omitted := len(s) - len(kept)
		candidate := kept
		if omitted > 0 {
			candidate += fmt.Sprintf("... (+%d bytes)", omitted)
		}
		enc := marshalCompactNoEscape(candidate)
		if len(enc) <= limit {
			return enc
		}
		if rawBudget <= 0 {
			break
		}
		// Scale down proportional to JSON escaping expansion.
		next := (rawBudget * (limit - 2 - suffixReserve)) / max(len(enc)-2, 1)
		if next >= rawBudget {
			next = rawBudget - max((len(enc)-limit)/2, 1)
		}
		rawBudget = max(next, 0)
	}
	summary := marshalCompactNoEscape(fmt.Sprintf("... (%d bytes)", len(s)))
	if len(summary) <= limit {
		return summary
	}
	return `"..."`
}

func compactJSONAnySliceToBudget(s []any, limit, depth int) string {
	return compactJSONSliceWithEncoder(len(s), limit, depth,
		func(e *compactJSONEncoder, idx int) error {
			return e.encodeValue(s[idx])
		},
		func(idx int) any {
			return s[idx]
		},
	)
}

func compactJSONMapSliceToBudget(s []map[string]any, limit, depth int) string {
	return compactJSONSliceWithEncoder(len(s), limit, depth,
		func(e *compactJSONEncoder, idx int) error {
			return e.encodeMap(s[idx])
		},
		func(idx int) any {
			return s[idx]
		},
	)
}

func compactJSONSliceToBudget(rv reflect.Value, limit, depth int) string {
	return compactJSONSliceWithEncoder(rv.Len(), limit, depth,
		func(e *compactJSONEncoder, idx int) error {
			return e.encodeValue(rv.Index(idx).Interface())
		},
		func(idx int) any {
			return rv.Index(idx).Interface()
		},
	)
}

func compactJSONSliceWithEncoder(n, limit, depth int, encodeElem func(*compactJSONEncoder, int) error, getElem func(int) any) string {
	if n == 0 {
		return "[]"
	}
	// Exact length of `"... (+<n> more items)"`
	markerWorstLen := len(`"... (+ more items)"`) + decimalLen(n)
	// Need at least "[" + marker + "]"
	if limit < markerWorstLen+2 {
		summary := marshalCompactNoEscape(fmt.Sprintf("[%d items]", n))
		if len(summary) <= limit {
			return summary
		}
		return `"..."`
	}

	avail := limit - 2 - markerWorstLen - 2 // brackets + marker + up to 2 commas
	if avail <= 0 {
		return "[" + marshalCompactNoEscape(fmt.Sprintf("... (+%d items)", n)) + "]"
	}

	headBudget := avail
	if avail >= 160 && n >= 4 {
		headBudget = (avail * 7) / 10
	}

	type byteRange struct {
		start int
		end   int
	}

	e := getCompactJSONEncoder(0)
	defer putCompactJSONEncoder(e)

	headBuf := make([]byte, 0, min(headBudget, 2048))
	headRanges := make([]byteRange, 0, min(n, 32))
	headUsed := 0
	for i := range n {
		sep := 0
		if len(headRanges) > 0 {
			sep = 1
		}
		elemBudget := headBudget - headUsed - sep
		if elemBudget <= 0 {
			break
		}
		e.buf.Reset()
		e.kvs = e.kvs[:0]
		e.active = e.active[:0]
		e.limit = elemBudget
		err := encodeElem(e, i)
		if err == nil && e.buf.Len() <= elemBudget {
			start := len(headBuf)
			headBuf = append(headBuf, e.buf.Bytes()...)
			headRanges = append(headRanges, byteRange{start: start, end: len(headBuf)})
			headUsed += sep + (len(headBuf) - start)
			continue
		}
		if err != nil && !errors.Is(err, errCompactJSONBudgetExceeded) {
			msg := fmt.Sprintf("[unserializable %T]", getElem(i))
			if len(msg) > elemBudget {
				break
			}
			start := len(headBuf)
			headBuf = append(headBuf, msg...)
			headRanges = append(headRanges, byteRange{start: start, end: len(headBuf)})
			headUsed += sep + len(msg)
			continue
		}
		if len(headRanges) == 0 && depth < maxCompactObjectDepth {
			comp := compactJSONValueToBudget(getElem(i), headBudget, depth+1)
			if len(comp) <= headBudget {
				start := len(headBuf)
				headBuf = append(headBuf, comp...)
				headRanges = append(headRanges, byteRange{start: start, end: len(headBuf)})
				headUsed += len(comp)
				continue
			}
		}
		break
	}

	tailBudget := avail - headUsed
	tailBuf := make([]byte, 0, min(max(tailBudget, 0), 1024))
	tailRanges := make([]byteRange, 0, min(n-len(headRanges), 16))
	tailUsed := 0
	if tailBudget > 0 && len(headRanges) < n {
		for j := n - 1; j >= len(headRanges); j-- {
			sep := 0
			if len(tailRanges) > 0 {
				sep = 1
			}
			elemBudget := tailBudget - tailUsed - sep
			if elemBudget <= 0 {
				break
			}
			e.buf.Reset()
			e.kvs = e.kvs[:0]
			e.active = e.active[:0]
			e.limit = elemBudget
			err := encodeElem(e, j)
			if err == nil && e.buf.Len() <= elemBudget {
				start := len(tailBuf)
				tailBuf = append(tailBuf, e.buf.Bytes()...)
				tailRanges = append(tailRanges, byteRange{start: start, end: len(tailBuf)})
				tailUsed += sep + (len(tailBuf) - start)
				continue
			}
			if err != nil && !errors.Is(err, errCompactJSONBudgetExceeded) {
				msg := fmt.Sprintf("[unserializable %T]", getElem(j))
				if len(msg) > elemBudget {
					break
				}
				start := len(tailBuf)
				tailBuf = append(tailBuf, msg...)
				tailRanges = append(tailRanges, byteRange{start: start, end: len(tailBuf)})
				tailUsed += sep + len(msg)
				continue
			}
			break
		}
		slices.Reverse(tailRanges)
	}

	assemble := func() string {
		omitted := n - len(headRanges) - len(tailRanges)
		var b strings.Builder
		b.Grow(min(limit, headUsed+tailUsed+markerWorstLen+8))
		b.WriteByte('[')
		first := true
		for _, r := range headRanges {
			if !first {
				b.WriteByte(',')
			}
			first = false
			b.Write(headBuf[r.start:r.end])
		}
		if omitted > 0 {
			if !first {
				b.WriteByte(',')
			}
			first = false
			b.WriteString(`"... (+`)
			appendInt(&b, int64(omitted))
			b.WriteString(` more items)"`)
		}
		for _, r := range tailRanges {
			if !first {
				b.WriteByte(',')
			}
			first = false
			b.Write(tailBuf[r.start:r.end])
		}
		b.WriteByte(']')
		return b.String()
	}

	out := assemble()
	for len(out) > limit {
		if len(tailRanges) > 0 {
			tailRanges = tailRanges[1:]
		} else if len(headRanges) > 0 {
			headRanges = headRanges[:len(headRanges)-1]
		} else {
			return "[" + marshalCompactNoEscape(fmt.Sprintf("... (+%d items)", n)) + "]"
		}
		out = assemble()
	}
	return out
}

// shouldRenderMultilineMap returns true when m is a map containing multiline
// text blobs (such as file contents returned via { a: fs.readLines(...), b: ... })
// where plain-text section rendering avoids JSON escaping (\n, \t, \") overhead.
func shouldRenderMultilineMap(m map[string]any) bool {
	if len(m) == 0 {
		return false
	}
	multilineBytes := 0
	for _, v := range m {
		if s, ok := v.(string); ok && strings.ContainsRune(s, '\n') {
			multilineBytes += len(s)
		}
	}
	return multilineBytes >= 120
}

func formatMultilineMapEntry(k string, v any) (string, bool) {
	if s, ok := v.(string); ok && strings.ContainsRune(s, '\n') {
		trimmed := strings.TrimRight(s, "\n")
		var b strings.Builder
		b.Grow(len(k) + len(trimmed) + 9)
		b.WriteString("=== ")
		b.WriteString(k)
		b.WriteString(" ===\n")
		b.WriteString(trimmed)
		return b.String(), true
	}
	return k + ": " + marshalCompactNoEscape(v), false
}

func renderMultilineMapFull(m map[string]any) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('\n')
		}
		entry, _ := formatMultilineMapEntry(k, m[k])
		b.WriteString(entry)
	}
	return b.String()
}

func trimPlainMultilineString(s string, limit int) string {
	trimmed := strings.TrimRight(s, "\n")
	if len(trimmed) <= limit {
		return trimmed
	}
	if limit <= 8 {
		return trimUTF8Prefix(trimmed, max(limit, 0))
	}
	suffixWorst := fmt.Sprintf("\n... (+%d bytes)", len(trimmed))
	if limit <= len(suffixWorst)+4 {
		return trimUTF8Prefix(trimmed, max(limit-3, 0)) + "..."
	}
	avail := limit - len(suffixWorst)
	prefix := trimUTF8Prefix(trimmed, avail)
	if nl := strings.LastIndexByte(prefix, '\n'); nl > avail/2 {
		prefix = prefix[:nl]
	}
	omitted := max(len(trimmed)-len(prefix), 1)
	out := prefix + fmt.Sprintf("\n... (+%d bytes)", omitted)
	if len(out) > limit {
		prefix = trimUTF8Prefix(prefix, max(len(prefix)-(len(out)-limit), 0))
		omitted = max(len(trimmed)-len(prefix), 1)
		out = prefix + fmt.Sprintf("\n... (+%d bytes)", omitted)
	}
	return out
}

func compactMultilineMapForBudget(m map[string]any, budget int) (string, bool) {
	if len(m) < 2 || budget < 64 {
		return "", false
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	type secEntry struct {
		idx         int
		isMultiline bool
		rawStr      string
		fullText    string
		hasFull     bool
		naturalSize int
	}
	entries := make([]secEntry, len(keys))
	sepBytes := len(keys) - 1
	avail := budget - sepBytes
	if avail < len(keys)*8 {
		return "", false
	}
	for i, k := range keys {
		v := m[k]
		if s, ok := v.(string); ok && strings.ContainsRune(s, '\n') {
			trimmed := strings.TrimRight(s, "\n")
			natSize := len(k) + len(trimmed) + 9 // "=== " + k + " ===\n" + trimmed
			if natSize > avail {
				entries[i] = secEntry{
					idx:         i,
					isMultiline: true,
					rawStr:      s,
					naturalSize: natSize,
				}
				continue
			}
			var b strings.Builder
			b.Grow(natSize)
			b.WriteString("=== ")
			b.WriteString(k)
			b.WriteString(" ===\n")
			b.WriteString(trimmed)
			entries[i] = secEntry{
				idx:         i,
				isMultiline: true,
				rawStr:      s,
				fullText:    b.String(),
				hasFull:     true,
				naturalSize: natSize,
			}
			continue
		}
		prefixLen := len(k) + 2 // k + ": "
		valAvail := avail - prefixLen
		minSize := estimateMinJSONSize(v)
		if valAvail <= 0 || minSize > valAvail {
			entries[i] = secEntry{
				idx:         i,
				naturalSize: max(prefixLen+minSize, avail+1),
			}
			continue
		}
		enc, ok := marshalCompactNoEscapeBounded(v, valAvail)
		if !ok {
			entries[i] = secEntry{
				idx:         i,
				naturalSize: max(prefixLen+minSize, avail+1),
			}
			continue
		}
		fullText := k + ": " + enc
		entries[i] = secEntry{
			idx:         i,
			fullText:    fullText,
			hasFull:     true,
			naturalSize: len(fullText),
		}
	}

	order := make([]int, len(keys))
	for i := range keys {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		if entries[a].naturalSize != entries[b].naturalSize {
			return entries[a].naturalSize - entries[b].naturalSize
		}
		return a - b
	})

	rendered := make([]string, len(keys))
	rem := avail
	left := len(keys)
	oversized := make([]int, 0, len(keys))
	for _, idx := range order {
		fairShare := rem / left
		if entries[idx].hasFull && entries[idx].naturalSize <= fairShare {
			rendered[idx] = entries[idx].fullText
			rem -= entries[idx].naturalSize
			left--
			continue
		}
		oversized = append(oversized, idx)
	}

	if len(oversized) > 0 {
		for j, idx := range oversized {
			share := rem / (len(oversized) - j)
			k := keys[idx]
			var part string
			if entries[idx].isMultiline {
				hdr := "=== " + k + " ===\n"
				bodyLimit := max(share-len(hdr), 0)
				if bodyLimit > 0 {
					part = hdr + trimPlainMultilineString(entries[idx].rawStr, bodyLimit)
				} else {
					part = trimUTF8Prefix(hdr, share)
				}
			} else {
				prefix := k + ": "
				valLimit := max(share-len(prefix), 4)
				part = prefix + compactJSONValueToBudget(m[k], valLimit, 1)
			}
			rendered[idx] = part
			rem -= len(part)
		}
	}

	out := strings.Join(rendered, "\n")
	if len(out) > budget {
		return "", false
	}
	return out, true
}

func compactedResultFooterMaxLen(outputID string, origLen, keyCount int, hintSuffix string) int {
	if outputID == "" {
		return len("[result truncated: showed / bytes (all  keys preserved)]\n") +
			decimalLen(origLen)*2 + decimalLen(keyCount)
	}
	const staticLen = len("[result truncated: showed ") +
		len("/") +
		len(" bytes (all ") +
		len(" keys preserved) | full: code_read({ outputId: ") +
		len(", outputOffset: 0") +
		len("]\n")
	var qbuf [128]byte
	quotedIDLen := len(strconv.AppendQuote(qbuf[:0], outputID))
	return staticLen + decimalLen(origLen)*2 + decimalLen(keyCount) + quotedIDLen + len(hintSuffix)
}

func writeCompactedResultFooter(b *strings.Builder, outputID string, shown, origLen, keyCount int, hintSuffix string) {
	if outputID == "" {
		b.WriteString("[result truncated: showed ")
		appendInt(b, int64(shown))
		b.WriteByte('/')
		appendInt(b, int64(origLen))
		b.WriteString(" bytes (all ")
		appendInt(b, int64(keyCount))
		b.WriteString(" keys preserved)]\n")
		return
	}
	b.WriteString("[result truncated: showed ")
	appendInt(b, int64(shown))
	b.WriteByte('/')
	appendInt(b, int64(origLen))
	b.WriteString(" bytes (all ")
	appendInt(b, int64(keyCount))
	b.WriteString(" keys preserved) | full: code_read({ outputId: ")
	appendQuoted(b, outputID)
	b.WriteString(", outputOffset: 0")
	b.WriteString(hintSuffix)
	b.WriteString("]\n")
}
