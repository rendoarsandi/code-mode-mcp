package main

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

const maxCompactObjectDepth = 3

// compactInlineObjectForBudget builds a valid JSON representation of a map
// that fits within budget bytes while preserving every top-level key and full small
// values, trimming only oversized nested arrays, strings, or objects.
func compactInlineObjectForBudget(m map[string]any, budget int) (string, bool) {
	if len(m) == 0 || budget < 64 {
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
	out, _ := compactJSONSliceToBudgetWithCount(rv, limit, depth)
	return out
}

func compactTopLevelJSONSliceForBudget(rv reflect.Value, budget int) (string, int, bool) {
	if !rv.IsValid() || rv.Kind() != reflect.Slice || rv.Len() == 0 || budget < 32 {
		return "", 0, false
	}
	out, shown := compactJSONSliceToBudgetWithCount(rv, budget, 0)
	if len(out) > budget || len(out) < 2 || out[0] != '[' || out[len(out)-1] != ']' {
		return "", 0, false
	}
	return out, shown, true
}

func compactJSONSliceToBudgetWithCount(rv reflect.Value, limit, depth int) (string, int) {
	n := rv.Len()
	if n == 0 {
		return "[]", 0
	}
	markerWorst := marshalCompactNoEscape(fmt.Sprintf("... (+%d more items)", n))
	// Need at least "[" + marker + "]"
	if limit < len(markerWorst)+2 {
		summary := marshalCompactNoEscape(fmt.Sprintf("[%d items]", n))
		if len(summary) <= limit {
			return summary, 0
		}
		return `"..."`, 0
	}

	avail := limit - 2 - len(markerWorst) - 2 // brackets + marker + up to 2 commas
	if avail <= 0 {
		return "[" + marshalCompactNoEscape(fmt.Sprintf("... (+%d items)", n)) + "]", 0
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
			return "[" + marshalCompactNoEscape(fmt.Sprintf("... (+%d items)", n)) + "]", 0
		}
		out = assemble()
	}
	return out, len(head) + len(tail)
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
	if len(m) == 0 || budget < 64 {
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
		naturalSize int
	}
	entries := make([]secEntry, len(keys))
	sepBytes := len(keys) - 1
	avail := budget - sepBytes
	if avail < len(keys)*8 {
		return "", false
	}
	for i, k := range keys {
		fullText, isML := formatMultilineMapEntry(k, m[k])
		raw := ""
		if isML {
			raw, _ = m[k].(string)
		}
		entries[i] = secEntry{
			idx:         i,
			isMultiline: isML,
			rawStr:      raw,
			fullText:    fullText,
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
		if entries[idx].naturalSize <= fairShare {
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
	b.WriteString("[result truncated: showed ")
	appendInt(b, int64(shown))
	b.WriteByte('/')
	appendInt(b, int64(origLen))
	if keyCount == 1 {
		b.WriteString(" bytes (1 key preserved)")
	} else {
		b.WriteString(" bytes (all ")
		appendInt(b, int64(keyCount))
		b.WriteString(" keys preserved)")
	}
	if outputID == "" {
		b.WriteString("]\n")
		return
	}
	b.WriteString(" | full: code_read({ outputId: ")
	appendQuoted(b, outputID)
	b.WriteString(", outputOffset: 0")
	b.WriteString(hintSuffix)
	b.WriteString("]\n")
}

type jsonMapExporter interface {
	ToJSON() map[string]any
}

type multilineSliceItem struct {
	header      string
	text        string
	isMultiline bool
}

func isCompactableSlice(v any) (reflect.Value, bool) {
	if v == nil {
		return reflect.Value{}, false
	}
	if _, isBytes := v.([]byte); isBytes {
		return reflect.Value{}, false
	}
	rv := reflect.ValueOf(v)
	if !rv.IsValid() || rv.Kind() != reflect.Slice || rv.Len() == 0 {
		return reflect.Value{}, false
	}
	if rv.Type().Elem().Kind() == reflect.Uint8 {
		return reflect.Value{}, false
	}
	return rv, true
}

func formatFileSymbolLabel(file, receiver, sym string, idx int) string {
	symPart := sym
	if receiver != "" {
		if symPart == "" {
			symPart = receiver
		} else if !strings.Contains(symPart, receiver) {
			symPart = receiver + "." + symPart
		}
	}
	switch {
	case file != "" && symPart != "":
		return file + ":" + symPart
	case file != "":
		return file
	case symPart != "":
		return symPart
	default:
		return fmt.Sprintf("[%d]", idx)
	}
}

func formatCompactIntList(nums []int) string {
	var b strings.Builder
	for i, n := range nums {
		if i > 0 {
			b.WriteByte(',')
		}
		appendInt(&b, int64(n))
	}
	return b.String()
}

func buildMultilineSectionHeader(label string, meta []string) string {
	if len(meta) == 0 {
		return "=== " + label + " ==="
	}
	return "=== " + label + " (" + strings.Join(meta, ", ") + ") ==="
}

func extractIntFromAny(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case int32:
		return int(x), true
	case float64:
		return int(x), true
	case float32:
		return int(x), true
	default:
		return 0, false
	}
}

func extractIntListFromAny(v any) (string, bool) {
	switch x := v.(type) {
	case []int:
		if len(x) == 0 {
			return "", false
		}
		return formatCompactIntList(x), true
	case []any:
		if len(x) == 0 {
			return "", false
		}
		nums := make([]int, 0, len(x))
		for _, elem := range x {
			n, ok := extractIntFromAny(elem)
			if !ok {
				return "", false
			}
			nums = append(nums, n)
		}
		return formatCompactIntList(nums), true
	default:
		return "", false
	}
}

func extractItemFromMap(m map[string]any, idx int) multilineSliceItem {
	text, _ := m["text"].(string)
	file, _ := m["path"].(string)
	if file == "" {
		file, _ = m["file"].(string)
	}
	sym, _ := m["symbol"].(string)
	if sym == "" {
		sym, _ = m["caller"].(string)
	}
	if sym == "" {
		sym, _ = m["name"].(string)
	}
	receiver, _ := m["receiver"].(string)
	label := formatFileSymbolLabel(file, receiver, sym, idx)

	meta := make([]string, 0, 4)
	startLine, hasStart := extractIntFromAny(m["startLine"])
	endLine, hasEnd := extractIntFromAny(m["endLine"])
	if hasStart && hasEnd && startLine > 0 && endLine > 0 {
		meta = append(meta, fmt.Sprintf("L%d-%d", startLine, endLine))
	} else if line, hasLine := extractIntFromAny(m["line"]); hasLine && line > 0 {
		meta = append(meta, fmt.Sprintf("L%d", line))
	} else if lines, hasLines := extractIntFromAny(m["lines"]); hasLines && lines > 0 {
		meta = append(meta, fmt.Sprintf("%dL", lines))
	}
	if hits, ok := extractIntListFromAny(m["hitLines"]); ok {
		meta = append(meta, "hits="+hits)
	}
	if matches, ok := extractIntListFromAny(m["matches"]); ok {
		meta = append(meta, "matches="+matches)
	}
	if trunc, ok := m["truncated"].(bool); ok && trunc {
		meta = append(meta, "truncated")
	}
	if exists, ok := m["exists"].(bool); ok && !exists {
		meta = append(meta, "exists=false")
	}
	if found, ok := m["found"].(bool); ok && !found {
		meta = append(meta, "found=false")
	}
	if errStr, ok := m["error"].(string); ok && errStr != "" {
		meta = append(meta, "error="+marshalCompactNoEscape(errStr))
	}
	if sugg, ok := m["suggestions"]; ok && sugg != nil {
		enc := marshalCompactNoEscape(sugg)
		if enc != "[]" && enc != "null" {
			meta = append(meta, "suggestions="+enc)
		}
	}

	var extraKeys []string
	for k := range m {
		switch k {
		case "text", "path", "file", "symbol", "caller", "name", "receiver",
			"startLine", "endLine", "line", "lines", "hitLines", "matches",
			"truncated", "exists", "found", "error", "suggestions",
			"signature", "size", "snippets":
			continue
		default:
			extraKeys = append(extraKeys, k)
		}
	}
	if len(extraKeys) > 0 {
		slices.Sort(extraKeys)
		for _, k := range extraKeys {
			val := compactJSONValueToBudget(m[k], 80, 1)
			meta = append(meta, k+"="+val)
		}
	}

	return multilineSliceItem{
		header:      buildMultilineSectionHeader(label, meta),
		text:        text,
		isMultiline: strings.ContainsRune(text, '\n'),
	}
}

func extractItemFromReadMany(r readManyResult, idx int) multilineSliceItem {
	label := formatFileSymbolLabel(r.Path, "", "", idx)
	meta := make([]string, 0, 4)
	if r.StartLine > 0 && r.EndLine > 0 {
		meta = append(meta, fmt.Sprintf("L%d-%d", r.StartLine, r.EndLine))
	} else if r.Lines > 0 {
		meta = append(meta, fmt.Sprintf("%dL", r.Lines))
	}
	if r.Truncated {
		meta = append(meta, "truncated")
	}
	if !r.Exists {
		meta = append(meta, "exists=false")
	}
	if r.Error != "" {
		meta = append(meta, "error="+marshalCompactNoEscape(r.Error))
	}
	return multilineSliceItem{
		header:      buildMultilineSectionHeader(label, meta),
		text:        r.Text,
		isMultiline: strings.ContainsRune(r.Text, '\n'),
	}
}

func extractItemFromReadFn(r readFnResult, idx int) multilineSliceItem {
	label := formatFileSymbolLabel(r.File, r.Receiver, r.Symbol, idx)
	meta := make([]string, 0, 4)
	if r.StartLine > 0 && r.EndLine > 0 {
		meta = append(meta, fmt.Sprintf("L%d-%d", r.StartLine, r.EndLine))
	}
	if r.Truncated {
		meta = append(meta, "truncated")
	}
	if !r.Found {
		meta = append(meta, "found=false")
	}
	if len(r.Matches) > 0 {
		meta = append(meta, "matches="+formatCompactIntList(r.Matches))
	}
	if len(r.Suggestions) > 0 {
		meta = append(meta, "suggestions="+marshalCompactNoEscape(r.Suggestions))
	}
	return multilineSliceItem{
		header:      buildMultilineSectionHeader(label, meta),
		text:        r.Text,
		isMultiline: strings.ContainsRune(r.Text, '\n'),
	}
}

func extractItemFromGrepFn(e grepFnEntry, idx int) multilineSliceItem {
	label := formatFileSymbolLabel(e.File, e.Receiver, e.Symbol, idx)
	meta := make([]string, 0, 4)
	if e.StartLine > 0 && e.EndLine > 0 {
		meta = append(meta, fmt.Sprintf("L%d-%d", e.StartLine, e.EndLine))
	}
	if len(e.HitLines) > 0 {
		meta = append(meta, "hits="+formatCompactIntList(e.HitLines))
	}
	if e.Truncated {
		meta = append(meta, "truncated")
	}
	if !e.Found {
		meta = append(meta, "found=false")
	}
	return multilineSliceItem{
		header:      buildMultilineSectionHeader(label, meta),
		text:        e.Text,
		isMultiline: strings.ContainsRune(e.Text, '\n'),
	}
}

func extractItemFromCaller(e callerEntry, idx int) multilineSliceItem {
	label := formatFileSymbolLabel(e.File, e.Receiver, e.Caller, idx)
	meta := make([]string, 0, 3)
	if e.StartLine > 0 && e.EndLine > 0 {
		meta = append(meta, fmt.Sprintf("L%d-%d", e.StartLine, e.EndLine))
	}
	if len(e.HitLines) > 0 {
		meta = append(meta, "hits="+formatCompactIntList(e.HitLines))
	}
	return multilineSliceItem{
		header:      buildMultilineSectionHeader(label, meta),
		text:        e.Text,
		isMultiline: strings.ContainsRune(e.Text, '\n'),
	}
}

func extractItemFromReflectStruct(rv reflect.Value, idx int) (multilineSliceItem, bool) {
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return multilineSliceItem{}, false
		}
		rv = rv.Elem()
	}
	if rv.Kind() != reflect.Struct {
		return multilineSliceItem{}, false
	}
	rt := rv.Type()
	m := make(map[string]any, rt.NumField())
	for i := range rt.NumField() {
		f := rt.Field(i)
		if !f.IsExported() {
			continue
		}
		name := f.Name
		if tag := f.Tag.Get("json"); tag != "" {
			if tag == "-" {
				continue
			}
			tagName, _, _ := strings.Cut(tag, ",")
			if tagName != "" {
				name = tagName
			}
		} else {
			name = strings.ToLower(name[:1]) + name[1:]
		}
		fv := rv.Field(i)
		if fv.IsZero() && name != "exists" && name != "found" {
			continue
		}
		m[name] = fv.Interface()
	}
	return extractItemFromMap(m, idx), true
}

func extractMultilineSliceElement(elem any, idx int) (multilineSliceItem, bool) {
	if elem == nil {
		return multilineSliceItem{}, false
	}
	switch x := elem.(type) {
	case readManyResult:
		return extractItemFromReadMany(x, idx), true
	case *readManyResult:
		if x == nil {
			return multilineSliceItem{}, false
		}
		return extractItemFromReadMany(*x, idx), true
	case readFnResult:
		return extractItemFromReadFn(x, idx), true
	case *readFnResult:
		if x == nil {
			return multilineSliceItem{}, false
		}
		return extractItemFromReadFn(*x, idx), true
	case grepFnEntry:
		return extractItemFromGrepFn(x, idx), true
	case *grepFnEntry:
		if x == nil {
			return multilineSliceItem{}, false
		}
		return extractItemFromGrepFn(*x, idx), true
	case callerEntry:
		return extractItemFromCaller(x, idx), true
	case *callerEntry:
		if x == nil {
			return multilineSliceItem{}, false
		}
		return extractItemFromCaller(*x, idx), true
	case map[string]any:
		if x == nil {
			return multilineSliceItem{}, false
		}
		return extractItemFromMap(x, idx), true
	case jsonMapExporter:
		rv := reflect.ValueOf(elem)
		if rv.Kind() == reflect.Pointer && rv.IsNil() {
			return multilineSliceItem{}, false
		}
		return extractItemFromMap(x.ToJSON(), idx), true
	default:
		return extractItemFromReflectStruct(reflect.ValueOf(elem), idx)
	}
}

// extractMultilineSliceItems returns parsed section items and true when v is a
// slice ([]any or typed Go slice) whose elements are maps or structs with a
// multiline "text" field totaling at least 120 bytes (matching shouldRenderMultilineMap).
func extractMultilineSliceItems(v any) ([]multilineSliceItem, bool) {
	if v == nil {
		return nil, false
	}
	switch s := v.(type) {
	case []readManyResult:
		if len(s) == 0 {
			return nil, false
		}
		mlBytes := 0
		for i := range s {
			if strings.ContainsRune(s[i].Text, '\n') {
				mlBytes += len(s[i].Text)
			}
		}
		if mlBytes < 120 {
			return nil, false
		}
		items := make([]multilineSliceItem, len(s))
		for i := range s {
			items[i] = extractItemFromReadMany(s[i], i)
		}
		return items, true
	case []readFnResult:
		if len(s) == 0 {
			return nil, false
		}
		mlBytes := 0
		for i := range s {
			if strings.ContainsRune(s[i].Text, '\n') {
				mlBytes += len(s[i].Text)
			}
		}
		if mlBytes < 120 {
			return nil, false
		}
		items := make([]multilineSliceItem, len(s))
		for i := range s {
			items[i] = extractItemFromReadFn(s[i], i)
		}
		return items, true
	case []grepFnEntry:
		if len(s) == 0 {
			return nil, false
		}
		mlBytes := 0
		for i := range s {
			if strings.ContainsRune(s[i].Text, '\n') {
				mlBytes += len(s[i].Text)
			}
		}
		if mlBytes < 120 {
			return nil, false
		}
		items := make([]multilineSliceItem, len(s))
		for i := range s {
			items[i] = extractItemFromGrepFn(s[i], i)
		}
		return items, true
	case []*grepFnEntry:
		if len(s) == 0 {
			return nil, false
		}
		mlBytes := 0
		for _, e := range s {
			if e == nil {
				return nil, false
			}
			if strings.ContainsRune(e.Text, '\n') {
				mlBytes += len(e.Text)
			}
		}
		if mlBytes < 120 {
			return nil, false
		}
		items := make([]multilineSliceItem, len(s))
		for i, e := range s {
			items[i] = extractItemFromGrepFn(*e, i)
		}
		return items, true
	case []*callerEntry:
		if len(s) == 0 {
			return nil, false
		}
		mlBytes := 0
		for _, e := range s {
			if e == nil {
				return nil, false
			}
			if strings.ContainsRune(e.Text, '\n') {
				mlBytes += len(e.Text)
			}
		}
		if mlBytes < 120 {
			return nil, false
		}
		items := make([]multilineSliceItem, len(s))
		for i, e := range s {
			items[i] = extractItemFromCaller(*e, i)
		}
		return items, true
	case []map[string]any:
		if len(s) == 0 {
			return nil, false
		}
		mlBytes := 0
		for _, m := range s {
			if m == nil {
				return nil, false
			}
			if txt, ok := m["text"].(string); ok && strings.ContainsRune(txt, '\n') {
				mlBytes += len(txt)
			}
		}
		if mlBytes < 120 {
			return nil, false
		}
		items := make([]multilineSliceItem, len(s))
		for i, m := range s {
			items[i] = extractItemFromMap(m, i)
		}
		return items, true
	case []any:
		if len(s) == 0 {
			return nil, false
		}
		items := make([]multilineSliceItem, len(s))
		mlBytes := 0
		for i, elem := range s {
			item, ok := extractMultilineSliceElement(elem, i)
			if !ok {
				return nil, false
			}
			if item.isMultiline {
				mlBytes += len(item.text)
			}
			items[i] = item
		}
		if mlBytes < 120 {
			return nil, false
		}
		return items, true
	}

	rv, ok := isCompactableSlice(v)
	if !ok {
		return nil, false
	}
	elemKind := rv.Type().Elem().Kind()
	if elemKind != reflect.Struct && elemKind != reflect.Map && elemKind != reflect.Pointer && elemKind != reflect.Interface {
		return nil, false
	}
	n := rv.Len()
	items := make([]multilineSliceItem, n)
	mlBytes := 0
	for i := range n {
		item, ok := extractMultilineSliceElement(rv.Index(i).Interface(), i)
		if !ok {
			return nil, false
		}
		if item.isMultiline {
			mlBytes += len(item.text)
		}
		items[i] = item
	}
	if mlBytes < 120 {
		return nil, false
	}
	return items, true
}

func formatMultilineSliceItemFull(item multilineSliceItem) string {
	if item.text == "" {
		return item.header
	}
	trimmed := strings.TrimRight(item.text, "\n")
	var b strings.Builder
	b.Grow(len(item.header) + 1 + len(trimmed))
	b.WriteString(item.header)
	b.WriteByte('\n')
	b.WriteString(trimmed)
	return b.String()
}

func renderMultilineSliceFull(items []multilineSliceItem) string {
	var b strings.Builder
	total := max(len(items)-1, 0)
	for _, item := range items {
		total += len(item.header)
		if item.text != "" {
			total += 1 + len(item.text)
		}
	}
	b.Grow(total)
	for i, item := range items {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(item.header)
		if item.text != "" {
			b.WriteByte('\n')
			b.WriteString(strings.TrimRight(item.text, "\n"))
		}
	}
	return b.String()
}

func compactMultilineSliceForBudget(items []multilineSliceItem, budget int) (string, int, bool) {
	n := len(items)
	if n == 0 || budget < 64 {
		return "", 0, false
	}

	const minUsefulBody = 96
	fullTexts := make([]string, n)
	minNeededAll := max(n-1, 0)
	for i, item := range items {
		ft := formatMultilineSliceItemFull(item)
		fullTexts[i] = ft
		itemMin := len(ft)
		if item.text != "" {
			itemMin = min(len(ft), len(item.header)+1+minUsefulBody)
		}
		minNeededAll += itemMin
	}

	keepCount := n
	markerReserve := 0
	if minNeededAll > budget {
		// Too many items to give each a useful body; reserve room for omitted marker
		// and select as many leading items as fit cleanly.
		markerReserve = len(fmt.Sprintf("\n... (+%d more items)", n))
		availSelect := budget - markerReserve
		if availSelect < 32 {
			return "", 0, false
		}
		used := 0
		keepCount = 0
		for i, item := range items {
			sep := 0
			if keepCount > 0 {
				sep = 1
			}
			itemMin := len(fullTexts[i])
			if item.text != "" {
				itemMin = min(len(fullTexts[i]), len(item.header)+1+minUsefulBody)
			}
			if keepCount > 0 && used+sep+itemMin > availSelect {
				break
			}
			used += sep + itemMin
			keepCount++
		}
		if keepCount == 0 {
			return "", 0, false
		}
	}

	omitted := n - keepCount
	omittedMarker := ""
	if omitted > 0 {
		omittedMarker = fmt.Sprintf("\n... (+%d more items)", omitted)
	}

	avail := budget - len(omittedMarker) - max(keepCount-1, 0)
	if avail < keepCount*8 {
		return "", 0, false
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

	if len(oversized) > 0 {
		for j, idx := range oversized {
			share := rem / (len(oversized) - j)
			item := items[idx]
			var part string
			if item.text != "" {
				hdr := item.header + "\n"
				bodyLimit := share - len(hdr)
				if bodyLimit > 0 {
					part = hdr + trimPlainMultilineString(item.text, bodyLimit)
				} else {
					part = trimUTF8Prefix(item.header, max(share, 0))
				}
			} else {
				part = trimUTF8Prefix(item.header, max(share, 0))
			}
			rendered[idx] = part
			rem -= len(part)
		}
	}

	out := strings.Join(rendered, "\n") + omittedMarker
	if len(out) > budget {
		return "", 0, false
	}
	return out, keepCount, true
}

func compactedSliceFooterMaxLen(outputID string, origLen, totalItems int, hintSuffix string) int {
	summaryMax := max(
		len(" (all  items preserved)")+decimalLen(totalItems),
		len(" (/ items shown)")+decimalLen(totalItems)*2,
	)
	if outputID == "" {
		return len("[result truncated: showed / bytes]\n") + decimalLen(origLen)*2 + summaryMax
	}
	const staticLen = len("[result truncated: showed ") +
		len("/") +
		len(" bytes | full: code_read({ outputId: ") +
		len(", outputOffset: 0") +
		len("]\n")
	var qbuf [128]byte
	quotedIDLen := len(strconv.AppendQuote(qbuf[:0], outputID))
	return staticLen + decimalLen(origLen)*2 + summaryMax + quotedIDLen + len(hintSuffix)
}

func writeCompactedSliceFooter(b *strings.Builder, outputID string, shown, origLen, shownItems, totalItems int, hintSuffix string) {
	b.WriteString("[result truncated: showed ")
	appendInt(b, int64(shown))
	b.WriteByte('/')
	appendInt(b, int64(origLen))
	b.WriteString(" bytes (")
	if shownItems >= totalItems {
		if totalItems == 1 {
			b.WriteString("1 item preserved)")
		} else {
			b.WriteString("all ")
			appendInt(b, int64(totalItems))
			b.WriteString(" items preserved)")
		}
	} else {
		appendInt(b, int64(shownItems))
		b.WriteByte('/')
		appendInt(b, int64(totalItems))
		b.WriteString(" items shown)")
	}
	if outputID == "" {
		b.WriteString("]\n")
		return
	}
	b.WriteString(" | full: code_read({ outputId: ")
	appendQuoted(b, outputID)
	b.WriteString(", outputOffset: 0")
	b.WriteString(hintSuffix)
	b.WriteString("]\n")
}
