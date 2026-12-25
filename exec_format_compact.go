package main

import (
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
		if s, ok := v.(string); ok && len(s) > availVals {
			entries[i] = fieldEntry{idx: i, naturalSize: len(s) + 2}
			continue
		}
		enc := marshalCompactNoEscape(v)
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

func compactJSONSliceToBudget(rv reflect.Value, limit, depth int) string {
	n := rv.Len()
	if n == 0 {
		return "[]"
	}
	markerWorst := marshalCompactNoEscape(fmt.Sprintf("... (+%d more items)", n))
	// Need at least "[" + marker + "]"
	if limit < len(markerWorst)+2 {
		summary := marshalCompactNoEscape(fmt.Sprintf("[%d items]", n))
		if len(summary) <= limit {
			return summary
		}
		return `"..."`
	}

	avail := limit - 2 - len(markerWorst) - 2 // brackets + marker + up to 2 commas
	if avail <= 0 {
		return "[" + marshalCompactNoEscape(fmt.Sprintf("... (+%d items)", n)) + "]"
	}

	headBudget := avail
	if avail >= 160 && n >= 4 {
		headBudget = (avail * 7) / 10
	}

	head := make([]string, 0, min(n, 32))
	headUsed := 0
	for i := range n {
		elemVal := rv.Index(i).Interface()
		elem := marshalCompactNoEscape(elemVal)
		sep := 0
		if len(head) > 0 {
			sep = 1
		}
		if len(head) == 0 && len(elem) > headBudget && depth < maxCompactObjectDepth {
			elem = compactJSONValueToBudget(elemVal, headBudget, depth+1)
		}
		if headUsed+sep+len(elem) > headBudget {
			break
		}
		head = append(head, elem)
		headUsed += sep + len(elem)
	}

	tailBudget := avail - headUsed
	tail := make([]string, 0, min(n-len(head), 16))
	tailUsed := 0
	if tailBudget > 0 && len(head) < n {
		for j := n - 1; j >= len(head); j-- {
			elemVal := rv.Index(j).Interface()
			elem := marshalCompactNoEscape(elemVal)
			sep := 0
			if len(tail) > 0 {
				sep = 1
			}
			if tailUsed+sep+len(elem) > tailBudget {
				break
			}
			tail = append(tail, elem)
			tailUsed += sep + len(elem)
		}
		slices.Reverse(tail)
	}

	assemble := func() string {
		omitted := n - len(head) - len(tail)
		var b strings.Builder
		b.Grow(min(limit, headUsed+tailUsed+len(markerWorst)+8))
		b.WriteByte('[')
		first := true
		for _, item := range head {
			if !first {
				b.WriteByte(',')
			}
			first = false
			b.WriteString(item)
		}
		if omitted > 0 {
			if !first {
				b.WriteByte(',')
			}
			first = false
			b.WriteString(marshalCompactNoEscape(fmt.Sprintf("... (+%d more items)", omitted)))
		}
		for _, item := range tail {
			if !first {
				b.WriteByte(',')
			}
			first = false
			b.WriteString(item)
		}
		b.WriteByte(']')
		return b.String()
	}

	out := assemble()
	for len(out) > limit {
		if len(tail) > 0 {
			tail = tail[1:]
		} else if len(head) > 0 {
			head = head[:len(head)-1]
		} else {
			return "[" + marshalCompactNoEscape(fmt.Sprintf("... (+%d items)", n)) + "]"
		}
		out = assemble()
	}
	return out
}

func compactedResultFooterMaxLen(outputID string, origLen, keyCount int, hintSuffix string) int {
	if outputID == "" {
		return len("[result truncated: showed / bytes (all  keys preserved) — print filtered fields]\n") +
			decimalLen(origLen)*2 + decimalLen(keyCount)
	}
	const staticLen = len("[result truncated: showed ") +
		len("/") +
		len(" bytes (all ") +
		len(" keys preserved) | outputId=") +
		len(" — call code_read({ outputId: ") +
		len(", outputOffset: 0") +
		len(" for full raw JSON]\n")
	var qbuf [128]byte
	quotedIDLen := len(strconv.AppendQuote(qbuf[:0], outputID))
	return staticLen + decimalLen(origLen)*2 + decimalLen(keyCount) + len(outputID) + quotedIDLen + len(hintSuffix)
}

func writeCompactedResultFooter(b *strings.Builder, outputID string, shown, origLen, keyCount int, hintSuffix string) {
	if outputID == "" {
		b.WriteString("[result truncated: showed ")
		appendInt(b, int64(shown))
		b.WriteByte('/')
		appendInt(b, int64(origLen))
		b.WriteString(" bytes (all ")
		appendInt(b, int64(keyCount))
		b.WriteString(" keys preserved) — print filtered fields]\n")
		return
	}
	b.WriteString("[result truncated: showed ")
	appendInt(b, int64(shown))
	b.WriteByte('/')
	appendInt(b, int64(origLen))
	b.WriteString(" bytes (all ")
	appendInt(b, int64(keyCount))
	b.WriteString(" keys preserved) | outputId=")
	b.WriteString(outputID)
	b.WriteString(" — call code_read({ outputId: ")
	appendQuoted(b, outputID)
	b.WriteString(", outputOffset: 0")
	b.WriteString(hintSuffix)
	b.WriteString(" for full raw JSON]\n")
}
