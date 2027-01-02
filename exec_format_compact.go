package main

import (
	"errors"
	"fmt"
	"math"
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

// compactInlineObjectForBudgetWithSpans reuses pre-encoded sorted top-level key
// and value byte spans from rendered when available, avoiding redundant key
// sorting, key encoding, and bounded serialization of small or oversized fields.
func compactInlineObjectForBudgetWithSpans(m map[string]any, budget int, rendered string, spans []renderedMapFieldSpan) (string, bool) {
	if len(m) == 0 || budget < 64 {
		return "", false
	}
	if len(spans) != len(m) {
		return compactInlineObjectDepth(m, budget, 0)
	}

	n := len(spans)
	wrapperBytes := 2 // '{' + '}'
	if n > 1 {
		wrapperBytes += n - 1 // ',' separators
	}
	for i := range spans {
		wrapperBytes += spans[i].keyEnd - spans[i].keyStart
	}
	availVals := budget - wrapperBytes
	if availVals < n*5 {
		return "", false
	}

	type fieldEntry struct {
		naturalSize int
		naturalJSON string
		hasNatural  bool
	}
	var stackEntries [16]fieldEntry
	var entries []fieldEntry
	if n <= len(stackEntries) {
		entries = stackEntries[:n]
	} else {
		entries = make([]fieldEntry, n)
	}
	for i := range spans {
		valLen := spans[i].valEnd - spans[i].valStart
		if valLen <= availVals {
			entries[i] = fieldEntry{
				naturalSize: valLen,
				naturalJSON: rendered[spans[i].valStart:spans[i].valEnd],
				hasNatural:  true,
			}
			continue
		}
		minSize := estimateMinJSONSize(m[spans[i].key])
		entries[i] = fieldEntry{
			naturalSize: max(minSize, availVals+1),
		}
	}

	var stackOrder [16]int
	var order []int
	if n <= len(stackOrder) {
		order = stackOrder[:n]
	} else {
		order = make([]int, n)
	}
	for i := range n {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		if entries[a].naturalSize != entries[b].naturalSize {
			return entries[a].naturalSize - entries[b].naturalSize
		}
		return a - b
	})

	var stackRenderedVals [16]string
	var renderedVals []string
	if n <= len(stackRenderedVals) {
		renderedVals = stackRenderedVals[:n]
	} else {
		renderedVals = make([]string, n)
	}
	var stackOversized [16]int
	var oversized []int
	if n <= len(stackOversized) {
		oversized = stackOversized[:0]
	} else {
		oversized = make([]int, 0, n)
	}

	rem := availVals
	left := n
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
		remLeft := len(oversized)
		for _, idx := range oversized {
			share := rem / remLeft
			comp := compactJSONValueToBudget(m[spans[idx].key], share, 1)
			renderedVals[idx] = comp
			rem -= len(comp)
			remLeft--
		}
	}

	totalLen := wrapperBytes
	for i := range renderedVals {
		totalLen += len(renderedVals[i])
	}
	if totalLen > budget {
		return "", false
	}

	var b strings.Builder
	b.Grow(totalLen)
	b.WriteByte('{')
	for i := range spans {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(rendered[spans[i].keyStart:spans[i].keyEnd])
		b.WriteString(renderedVals[i])
	}
	b.WriteByte('}')
	return b.String(), true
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
	out, _ := compactJSONSliceWithEncoder(len(s), limit, depth,
		func(e *compactJSONEncoder, idx int) error {
			return e.encodeValue(s[idx])
		},
		func(idx int) any {
			return s[idx]
		},
	)
	return out
}

func compactJSONMapSliceToBudget(s []map[string]any, limit, depth int) string {
	out, _ := compactJSONSliceWithEncoder(len(s), limit, depth,
		func(e *compactJSONEncoder, idx int) error {
			return e.encodeMap(s[idx])
		},
		func(idx int) any {
			return s[idx]
		},
	)
	return out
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
	return compactJSONSliceWithEncoder(rv.Len(), limit, depth,
		func(e *compactJSONEncoder, idx int) error {
			return e.encodeValue(rv.Index(idx).Interface())
		},
		func(idx int) any {
			return rv.Index(idx).Interface()
		},
	)
}

func compactJSONSliceWithEncoder(n, limit, depth int, encodeElem func(*compactJSONEncoder, int) error, getElem func(int) any) (string, int) {
	if n == 0 {
		return "[]", 0
	}
	// Exact length of `"... (+<n> more items)"`
	markerWorstLen := len(`"... (+ more items)"`) + decimalLen(n)
	// Need at least "[" + marker + "]"
	if limit < markerWorstLen+2 {
		summary := marshalCompactNoEscape(fmt.Sprintf("[%d items]", n))
		if len(summary) <= limit {
			return summary, 0
		}
		return `"..."`, 0
	}

	avail := limit - 2 - markerWorstLen - 2 // brackets + marker + up to 2 commas
	if avail <= 0 {
		return "[" + marshalCompactNoEscape(fmt.Sprintf("... (+%d items)", n)) + "]", 0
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
			return "[" + marshalCompactNoEscape(fmt.Sprintf("... (+%d items)", n)) + "]", 0
		}
		out = assemble()
	}
	return out, len(headRanges) + len(tailRanges)
}

type multilineMapEntryKind uint8

const (
	multilineMapEntryJSON multilineMapEntryKind = iota
	multilineMapEntryString
	multilineMapEntryMultilineSlice
	multilineMapEntrySearchSlice
	multilineMapEntryTabularSlice
	multilineMapEntryStringSlice
	multilineMapEntryCheck
	multilineMapEntryCheckAll
	multilineMapEntryShell
	multilineMapEntryShellSlice
	multilineMapEntryJobSlice
	multilineMapEntryNestedMap
)

type multilineMapEntry struct {
	key            string
	kind           multilineMapEntryKind
	rawStr         string
	multilineItems []multilineSliceItem
	searchSlice    searchSlice
	tabularSlice   tabularSlice
	stringSlice    stringSliceView
	checkVal       *checkResultView
	checkAllVal    *checkAllResultView
	shellVal       *shellResultView
	shellSlice     []shellResultView
	jobSlice       []JobSummary
	nestedMap      *classifiedMultilineMap
	rawVal         any
}

type classifiedMultilineMap struct {
	entries      []multilineMapEntry
	promote      bool
	sectionBytes int
	check        *checkResultView
	checkAll     *checkAllResultView
	shell        *shellResultView
}

const multilineMapMinSectionBytes = 120

func multilineSliceRenderedLen(items []multilineSliceItem) int {
	if len(items) == 0 {
		return 0
	}
	total := len(items) - 1
	for _, item := range items {
		total += len(item.header)
		if item.text != "" {
			total += 1 + len(strings.TrimRight(item.text, "\n"))
		}
	}
	return total
}

func estimateSearchSliceBytes(ss searchSlice) int {
	total := 0
	switch ss.kind {
	case searchSliceGrep, searchSliceZipGrep:
		lastFile := ""
		for i, h := range ss.grep {
			if i == 0 || h.File != lastFile {
				if i > 0 {
					total++
				}
				total += len(h.File) + 2
				lastFile = h.File
			} else {
				total++
			}
			total += decimalLen(h.Line) + 2 + len(h.Text)
		}
	case searchSliceSymbols:
		for i, sym := range ss.symbols {
			if i > 0 {
				total++
			}
			total += len(sym.Kind) + 1 + len(sym.Receiver) + len(sym.Name) + len(sym.Signature) + 8
		}
	case searchSliceGrepMany:
		for i, r := range ss.grepMany {
			if i > 0 {
				total++
			}
			total += len(r.Pattern) + len(r.Name) + 18
			lastFile := ""
			for j, h := range r.Hits {
				if j == 0 || h.File != lastFile {
					total += len(h.File) + 3
					lastFile = h.File
				} else {
					total++
				}
				total += decimalLen(h.Line) + 2 + len(h.Text)
			}
		}
	case searchSliceCallers:
		for i, c := range ss.callers {
			if i > 0 {
				total++
			}
			total += len(c.File) + len(c.Receiver) + len(c.Caller) + 14 + len(c.HitLines)*3
			for _, sn := range c.Snippets {
				total += len(sn) + 3
			}
		}
	case searchSliceFindSymbol:
		for i, h := range ss.findSymbol {
			if i > 0 {
				total++
			}
			total += len(h.File) + len(h.Kind) + len(h.Receiver) + len(h.Name) + len(h.Signature) + 12
		}
	case searchSliceZipEntries:
		for i, e := range ss.zipEntries {
			if i > 0 {
				total++
			}
			total += len(e.Name) + 24
		}
	case searchSliceEditFiles:
		for i, e := range ss.editFiles {
			if i > 0 {
				total++
			}
			total += len(e.File) + 3 + decimalLen(e.Occurrences)
			if e.Error != "" {
				total += 2 + len(e.Error)
			}
		}
	case searchSliceEditResults:
		for i, e := range ss.editResults {
			if i > 0 {
				total++
			}
			total += len(e.File) + 16
			if e.HasEditsApplied {
				total += 16
			}
			if e.Error != "" {
				total += 2 + len(e.Error)
			}
		}
	}
	return total
}
func classifyMultilineMapEntryAtDepth(k string, v any, depth int) (multilineMapEntry, int) {
	if s, ok := v.(string); ok && strings.ContainsRune(s, '\n') {
		return multilineMapEntry{
			key:    k,
			kind:   multilineMapEntryString,
			rawStr: s,
			rawVal: v,
		}, len(s)
	}
	if items, ok := extractMultilineSliceItems(v); ok {
		return multilineMapEntry{
			key:            k,
			kind:           multilineMapEntryMultilineSlice,
			multilineItems: items,
			rawVal:         v,
		}, multilineSliceRenderedLen(items)
	}
	if ss, ok := extractSearchSlice(v); ok {
		return multilineMapEntry{
			key:         k,
			kind:        multilineMapEntrySearchSlice,
			searchSlice: ss,
			rawVal:      v,
		}, estimateSearchSliceBytes(ss)
	}
	if shItems, ok := extractShellResultSlice(v); ok {
		return multilineMapEntry{
			key:        k,
			kind:       multilineMapEntryShellSlice,
			shellSlice: shItems,
			rawVal:     v,
		}, estimateShellResultSliceBytes(shItems)
	}
	if jobItems, ok := extractJobSummarySlice(v); ok {
		return multilineMapEntry{
			key:      k,
			kind:     multilineMapEntryJobSlice,
			jobSlice: jobItems,
			rawVal:   v,
		}, estimateJobSummarySliceBytes(jobItems)
	}
	if ts, ok := extractTabularSlice(v); ok {
		return multilineMapEntry{
			key:          k,
			kind:         multilineMapEntryTabularSlice,
			tabularSlice: ts,
			rawVal:       v,
		}, ts.totalBytes
	}
	if sv, ok := extractStringSliceView(v); ok {
		contrib := 0
		if sv.kind == stringSliceMultiline {
			contrib = sv.renderedLen
		}
		return multilineMapEntry{
			key:         k,
			kind:        multilineMapEntryStringSlice,
			stringSlice: sv,
			rawVal:      v,
		}, contrib
	}
	if m, ok := v.(map[string]any); ok {
		if chk, ok := extractCheckResultMap(m); ok {
			return multilineMapEntry{
				key:      k,
				kind:     multilineMapEntryCheck,
				checkVal: &chk,
				rawVal:   v,
			}, estimateCheckResultBytes(chk)
		}
		if ca, ok := extractCheckAllResultMap(m); ok {
			return multilineMapEntry{
				key:         k,
				kind:        multilineMapEntryCheckAll,
				checkAllVal: &ca,
				rawVal:      v,
			}, estimateCheckAllResultBytes(ca)
		}
		if sh, ok := extractShellResultMap(m); ok {
			est := 36 + len(sh.stdout)
			if sh.stderr != "" {
				est += 10 + len(sh.stderr)
			}
			return multilineMapEntry{
				key:      k,
				kind:     multilineMapEntryShell,
				shellVal: &sh,
				rawVal:   v,
			}, est
		}
		if depth == 0 && len(m) > 0 {
			child := classifyMultilineMapEntriesAtDepth(m, depth+1)
			if child.promote {
				hasMLString := false
				for _, ce := range child.entries {
					if ce.kind == multilineMapEntryString {
						hasMLString = true
						break
					}
				}
				if hasMLString && child.sectionBytes > 0 {
					return multilineMapEntry{
						key:       k,
						kind:      multilineMapEntryNestedMap,
						nestedMap: child,
						rawVal:    v,
					}, child.sectionBytes
				}
				body := renderClassifiedMultilineMapFull(child)
				if _, fits := marshalCompactNoEscapeBounded(m, len(body)); !fits {
					contrib := child.sectionBytes
					if contrib < len(body) {
						contrib = len(body)
					}
					return multilineMapEntry{
						key:       k,
						kind:      multilineMapEntryNestedMap,
						nestedMap: child,
						rawVal:    v,
					}, contrib
				}
			}
		}
	}
	return multilineMapEntry{
		key:    k,
		kind:   multilineMapEntryJSON,
		rawVal: v,
	}, 0
}

func classifyMultilineMapEntries(m map[string]any) *classifiedMultilineMap {
	return classifyMultilineMapEntriesAtDepth(m, 0)
}

func classifyMultilineMapEntriesAtDepth(m map[string]any, depth int) *classifiedMultilineMap {
	if chk, ok := extractCheckResultMap(m); ok {
		return &classifiedMultilineMap{
			promote:      true,
			sectionBytes: estimateCheckResultBytes(chk),
			check:        &chk,
		}
	}
	if ca, ok := extractCheckAllResultMap(m); ok {
		return &classifiedMultilineMap{
			promote:      true,
			sectionBytes: estimateCheckAllResultBytes(ca),
			checkAll:     &ca,
		}
	}
	if sh, ok := extractShellResultMap(m); ok {
		est := 36 + len(sh.stdout)
		if sh.stderr != "" {
			est += 10 + len(sh.stderr)
		}
		return &classifiedMultilineMap{
			promote:      true,
			sectionBytes: est,
			shell:        &sh,
		}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	entries := make([]multilineMapEntry, len(keys))
	sectionBytes := 0
	hasCheckEntry := false
	for i, k := range keys {
		entry, contrib := classifyMultilineMapEntryAtDepth(k, m[k], depth)
		entries[i] = entry
		sectionBytes += contrib
		if entry.kind == multilineMapEntryCheck || entry.kind == multilineMapEntryCheckAll ||
			entry.kind == multilineMapEntryShell || entry.kind == multilineMapEntryShellSlice ||
			entry.kind == multilineMapEntryJobSlice {
			hasCheckEntry = true
		}
	}
	promote := hasCheckEntry || sectionBytes >= multilineMapMinSectionBytes
	if !promote {
		promote = shouldPromoteGroupedPathMap(m, entries)
	}
	return &classifiedMultilineMap{
		entries:      entries,
		promote:      promote,
		sectionBytes: sectionBytes,
	}
}

const (
	groupedPathMapMinPaths    = 8
	groupedPathMapMinSaveByte = 64
)

func shouldPromoteGroupedPathMap(m map[string]any, entries []multilineMapEntry) bool {
	groupedPaths := 0
	hasGrouped := false
	promotedEst := max(len(entries)-1, 0)
	for _, e := range entries {
		switch e.kind {
		case multilineMapEntryStringSlice:
			if e.stringSlice.kind == stringSliceGroupedPaths {
				hasGrouped = true
				groupedPaths += len(e.stringSlice.items)
				promotedEst += len(e.key) + 9 + e.stringSlice.renderedLen
			} else {
				return false
			}
		case multilineMapEntryString:
			promotedEst += len(e.key) + 9 + len(strings.TrimRight(e.rawStr, "\n"))
		case multilineMapEntryTabularSlice:
			promotedEst += len(e.key) + 9 + e.tabularSlice.totalBytes
		default:
			jsonLen, ok := tabularScalarJSONLen(e.rawVal)
			if !ok {
				return false
			}
			promotedEst += len(e.key) + 2 + jsonLen
		}
	}
	if !hasGrouped || groupedPaths < groupedPathMapMinPaths {
		return false
	}
	// Require promoted text to save at least 64 bytes AND 15% vs compact JSON.
	minJSONForPct := (promotedEst*100 + 84) / 85
	threshold := max(promotedEst+groupedPathMapMinSaveByte, minJSONForPct)
	_, fits := marshalCompactNoEscapeBounded(m, threshold-1)
	return !fits
}

// classifyMultilineMap classifies each top-level entry of m once into multiline
// string, multiline slice, search slice, or generic JSON value, and returns
// (classified, true) when the map should be promoted to plain-text sections.
func classifyMultilineMap(m map[string]any) (*classifiedMultilineMap, bool) {
	if len(m) == 0 {
		return nil, false
	}
	cm := classifyMultilineMapEntries(m)
	if !cm.promote {
		return nil, false
	}
	return cm, true
}

// shouldRenderMultilineMap returns true when m is a map containing multiline
// text blobs or recognized code/search slices totaling at least 120 bytes,
// where plain-text section rendering avoids JSON escaping overhead.
func shouldRenderMultilineMap(m map[string]any) bool {
	_, ok := classifyMultilineMap(m)
	return ok
}

func formatSectionBlock(k, body string) string {
	var b strings.Builder
	b.Grow(len(k) + len(body) + 9)
	b.WriteString("=== ")
	b.WriteString(k)
	b.WriteString(" ===\n")
	b.WriteString(body)
	return b.String()
}

func formatClassifiedMultilineMapEntry(e multilineMapEntry) (string, bool) {
	switch e.kind {
	case multilineMapEntryString:
		return formatSectionBlock(e.key, strings.TrimRight(e.rawStr, "\n")), true
	case multilineMapEntryMultilineSlice:
		return formatSectionBlock(e.key, renderMultilineSliceFull(e.multilineItems)), true
	case multilineMapEntrySearchSlice:
		return formatSectionBlock(e.key, renderSearchSliceFull(e.searchSlice)), true
	case multilineMapEntryTabularSlice:
		return formatSectionBlock(e.key, renderTabularSliceFull(e.tabularSlice)), true
	case multilineMapEntryStringSlice:
		return formatSectionBlock(e.key, renderStringSliceFull(e.stringSlice)), true
	case multilineMapEntryCheck:
		return formatSectionBlock(e.key, renderCheckResultFull(*e.checkVal)), true
	case multilineMapEntryCheckAll:
		return formatSectionBlock(e.key, renderCheckAllResultFull(*e.checkAllVal)), true
	case multilineMapEntryShell:
		return formatSectionBlock(e.key, renderShellResultItemFull(-1, *e.shellVal)), true
	case multilineMapEntryNestedMap:
		return formatSectionBlock(e.key, renderClassifiedMultilineMapFull(e.nestedMap)), true
	case multilineMapEntryShellSlice:
		return formatSectionBlock(e.key, renderShellResultSliceFull(e.shellSlice)), true
	case multilineMapEntryJobSlice:
		return formatSectionBlock(e.key, renderJobSummarySliceFull(e.jobSlice)), true
	default:
		return e.key + ": " + marshalCompactNoEscape(e.rawVal), false
	}
}

func renderClassifiedMultilineMapFull(cm *classifiedMultilineMap) string {
	if cm.check != nil {
		return renderCheckResultFull(*cm.check)
	}
	if cm.checkAll != nil {
		return renderCheckAllResultFull(*cm.checkAll)
	}
	if cm.shell != nil {
		return renderShellResultItemFull(-1, *cm.shell)
	}
	var b strings.Builder
	for i, e := range cm.entries {
		if i > 0 {
			b.WriteByte('\n')
		}
		entry, _ := formatClassifiedMultilineMapEntry(e)
		b.WriteString(entry)
	}
	return b.String()
}

func formatPlainOmittedSuffix(trimmed, prefix string, includeLines bool) string {
	omittedBytes := max(len(trimmed)-len(prefix), 1)
	if includeLines {
		rest := trimmed[len(prefix):]
		omittedLines := 0
		if strings.HasPrefix(rest, "\n") {
			if restBody := rest[1:]; restBody != "" {
				omittedLines = strings.Count(restBody, "\n") + 1
			}
		} else {
			omittedLines = strings.Count(rest, "\n")
		}
		if omittedLines > 0 {
			return fmt.Sprintf("\n... (+%d lines, +%d bytes)", omittedLines, omittedBytes)
		}
	}
	return fmt.Sprintf("\n... (+%d bytes)", omittedBytes)
}

func trimPlainMultilineString(s string, limit int) string {
	trimmed := strings.TrimRight(s, "\n")
	if len(trimmed) <= limit {
		return trimmed
	}
	if limit <= 8 {
		return trimUTF8Prefix(trimmed, max(limit, 0))
	}
	includeLines := strings.IndexByte(trimmed, '\n') >= 0
	var suffixWorst string
	if includeLines {
		totalLines := strings.Count(trimmed, "\n") + 1
		suffixWorst = fmt.Sprintf("\n... (+%d lines, +%d bytes)", totalLines, len(trimmed))
		if limit <= len(suffixWorst)+4 {
			includeLines = false
		}
	}
	if !includeLines {
		suffixWorst = fmt.Sprintf("\n... (+%d bytes)", len(trimmed))
		if limit <= len(suffixWorst)+4 {
			return trimUTF8Prefix(trimmed, max(limit-3, 0)) + "..."
		}
	}
	avail := limit - len(suffixWorst)
	prefix := trimUTF8Prefix(trimmed, avail)
	if nl := strings.LastIndexByte(prefix, '\n'); nl > avail/2 {
		prefix = prefix[:nl]
	}
	out := prefix + formatPlainOmittedSuffix(trimmed, prefix, includeLines)
	for i := 0; i < 2 && len(out) > limit; i++ {
		prefix = trimUTF8Prefix(prefix, max(len(prefix)-(len(out)-limit), 0))
		out = prefix + formatPlainOmittedSuffix(trimmed, prefix, includeLines)
	}
	if len(out) > limit {
		return trimUTF8Prefix(trimmed, max(limit-3, 0)) + "..."
	}
	return out
}

func compactClassifiedMultilineMapForBudget(cm *classifiedMultilineMap, budget int) (string, bool) {
	if cm == nil || budget < 64 {
		return "", false
	}
	if cm.check != nil {
		return compactCheckResultForBudget(*cm.check, budget)
	}
	if cm.checkAll != nil {
		return compactCheckAllResultForBudget(*cm.checkAll, budget)
	}
	if cm.shell != nil {
		return compactShellResultItemToBudget(-1, *cm.shell, budget), true
	}
	if len(cm.entries) == 0 {
		return "", false
	}
	n := len(cm.entries)

	type secEntry struct {
		idx         int
		fullText    string
		hasFull     bool
		naturalSize int
	}
	entries := make([]secEntry, n)
	sepBytes := n - 1
	avail := budget - sepBytes
	if avail < n*8 {
		return "", false
	}
	for i, e := range cm.entries {
		k := e.key
		switch e.kind {
		case multilineMapEntryString:
			trimmed := strings.TrimRight(e.rawStr, "\n")
			natSize := len(k) + len(trimmed) + 9 // "=== " + k + " ===\n" + trimmed
			if natSize > avail {
				entries[i] = secEntry{
					idx:         i,
					naturalSize: natSize,
				}
				continue
			}
			entries[i] = secEntry{
				idx:         i,
				fullText:    formatSectionBlock(k, trimmed),
				hasFull:     true,
				naturalSize: natSize,
			}
		case multilineMapEntryMultilineSlice:
			natSize := len(k) + 9 + multilineSliceRenderedLen(e.multilineItems)
			if natSize > avail {
				entries[i] = secEntry{
					idx:         i,
					naturalSize: natSize,
				}
				continue
			}
			fullText := formatSectionBlock(k, renderMultilineSliceFull(e.multilineItems))
			entries[i] = secEntry{
				idx:         i,
				fullText:    fullText,
				hasFull:     true,
				naturalSize: len(fullText),
			}
		case multilineMapEntrySearchSlice:
			estSize := len(k) + 9 + estimateSearchSliceBytes(e.searchSlice)
			if estSize > avail*2 {
				entries[i] = secEntry{
					idx:         i,
					naturalSize: max(estSize, avail+1),
				}
				continue
			}
			body := renderSearchSliceFull(e.searchSlice)
			natSize := len(k) + 9 + len(body)
			if natSize > avail {
				entries[i] = secEntry{
					idx:         i,
					naturalSize: natSize,
				}
				continue
			}
			entries[i] = secEntry{
				idx:         i,
				fullText:    formatSectionBlock(k, body),
				hasFull:     true,
				naturalSize: natSize,
			}
		case multilineMapEntryTabularSlice:
			natSize := len(k) + 9 + e.tabularSlice.totalBytes
			if natSize > avail {
				entries[i] = secEntry{
					idx:         i,
					naturalSize: natSize,
				}
				continue
			}
			fullText := formatSectionBlock(k, renderTabularSliceFull(e.tabularSlice))
			entries[i] = secEntry{
				idx:         i,
				fullText:    fullText,
				hasFull:     true,
				naturalSize: len(fullText),
			}
		case multilineMapEntryStringSlice:
			natSize := len(k) + 9 + e.stringSlice.renderedLen
			if natSize > avail {
				entries[i] = secEntry{
					idx:         i,
					naturalSize: natSize,
				}
				continue
			}
			fullText := formatSectionBlock(k, renderStringSliceFull(e.stringSlice))
			entries[i] = secEntry{
				idx:         i,
				fullText:    fullText,
				hasFull:     true,
				naturalSize: len(fullText),
			}
		case multilineMapEntryCheck:
			body := renderCheckResultFull(*e.checkVal)
			natSize := len(k) + 9 + len(body)
			if natSize > avail {
				entries[i] = secEntry{
					idx:         i,
					naturalSize: natSize,
				}
				continue
			}
			entries[i] = secEntry{
				idx:         i,
				fullText:    formatSectionBlock(k, body),
				hasFull:     true,
				naturalSize: natSize,
			}
		case multilineMapEntryCheckAll:
			body := renderCheckAllResultFull(*e.checkAllVal)
			natSize := len(k) + 9 + len(body)
			if natSize > avail {
				entries[i] = secEntry{
					idx:         i,
					naturalSize: natSize,
				}
				continue
			}
			entries[i] = secEntry{
				idx:         i,
				fullText:    formatSectionBlock(k, body),
				hasFull:     true,
				naturalSize: natSize,
			}
		case multilineMapEntryShell:
			body := renderShellResultItemFull(-1, *e.shellVal)
			natSize := len(k) + 9 + len(body)
			if natSize > avail {
				entries[i] = secEntry{
					idx:         i,
					naturalSize: natSize,
				}
				continue
			}
			entries[i] = secEntry{
				idx:         i,
				fullText:    formatSectionBlock(k, body),
				hasFull:     true,
				naturalSize: natSize,
			}
		case multilineMapEntryNestedMap:
			body := renderClassifiedMultilineMapFull(e.nestedMap)
			natSize := len(k) + 9 + len(body)
			if natSize > avail {
				entries[i] = secEntry{
					idx:         i,
					naturalSize: natSize,
				}
				continue
			}
			entries[i] = secEntry{
				idx:         i,
				fullText:    formatSectionBlock(k, body),
				hasFull:     true,
				naturalSize: natSize,
			}
		case multilineMapEntryShellSlice:
			body := renderShellResultSliceFull(e.shellSlice)
			natSize := len(k) + 9 + len(body)
			if natSize > avail {
				entries[i] = secEntry{
					idx:         i,
					naturalSize: natSize,
				}
				continue
			}
			entries[i] = secEntry{
				idx:         i,
				fullText:    formatSectionBlock(k, body),
				hasFull:     true,
				naturalSize: natSize,
			}
		case multilineMapEntryJobSlice:
			body := renderJobSummarySliceFull(e.jobSlice)
			natSize := len(k) + 9 + len(body)
			if natSize > avail {
				entries[i] = secEntry{
					idx:         i,
					naturalSize: natSize,
				}
				continue
			}
			entries[i] = secEntry{
				idx:         i,
				fullText:    formatSectionBlock(k, body),
				hasFull:     true,
				naturalSize: natSize,
			}
		default: // multilineMapEntryJSON
			prefixLen := len(k) + 2 // k + ": "
			valAvail := avail - prefixLen
			minSize := estimateMinJSONSize(e.rawVal)
			if valAvail <= 0 || minSize > valAvail {
				entries[i] = secEntry{
					idx:         i,
					naturalSize: max(prefixLen+minSize, avail+1),
				}
				continue
			}
			enc, ok := marshalCompactNoEscapeBounded(e.rawVal, valAvail)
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
	}

	order := make([]int, n)
	for i := range n {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		if entries[a].naturalSize != entries[b].naturalSize {
			return entries[a].naturalSize - entries[b].naturalSize
		}
		return a - b
	})

	rendered := make([]string, n)
	rem := avail
	left := n
	oversized := make([]int, 0, n)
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
			e := cm.entries[idx]
			k := e.key
			var part string
			switch e.kind {
			case multilineMapEntryString:
				hdr := "=== " + k + " ===\n"
				bodyLimit := max(share-len(hdr), 0)
				if bodyLimit > 0 {
					part = hdr + trimPlainMultilineString(e.rawStr, bodyLimit)
				} else {
					part = trimUTF8Prefix(hdr, max(share, 0))
				}
			case multilineMapEntryMultilineSlice:
				hdr := "=== " + k + " ===\n"
				bodyLimit := share - len(hdr)
				if bodyLimit > 0 {
					if compactedBody, _, ok := compactMultilineSliceForBudget(e.multilineItems, bodyLimit); ok {
						part = hdr + compactedBody
					} else {
						part = hdr + trimPlainMultilineString(renderMultilineSliceFull(e.multilineItems), bodyLimit)
					}
				} else {
					part = trimUTF8Prefix(hdr, max(share, 0))
				}
			case multilineMapEntrySearchSlice:
				hdr := "=== " + k + " ===\n"
				bodyLimit := share - len(hdr)
				if bodyLimit > 0 {
					if compactedBody, _, _, ok := compactSearchSliceForBudget(e.searchSlice, bodyLimit); ok {
						part = hdr + compactedBody
					} else {
						part = hdr + trimPlainMultilineString(renderSearchSliceFull(e.searchSlice), bodyLimit)
					}
				} else {
					part = trimUTF8Prefix(hdr, max(share, 0))
				}
			case multilineMapEntryTabularSlice:
				hdr := "=== " + k + " ===\n"
				bodyLimit := share - len(hdr)
				if bodyLimit > 0 {
					if compactedBody, _, _, ok := compactTabularSliceForBudget(e.tabularSlice, bodyLimit); ok {
						part = hdr + compactedBody
					} else {
						part = hdr + trimPlainMultilineString(renderTabularSliceFull(e.tabularSlice), bodyLimit)
					}
				} else {
					part = trimUTF8Prefix(hdr, max(share, 0))
				}
			case multilineMapEntryStringSlice:
				hdr := "=== " + k + " ===\n"
				bodyLimit := share - len(hdr)
				if bodyLimit > 0 {
					if compactedBody, _, _, ok := compactStringSliceForBudget(e.stringSlice, bodyLimit); ok {
						part = hdr + compactedBody
					} else {
						part = hdr + trimPlainMultilineString(renderStringSliceFull(e.stringSlice), bodyLimit)
					}
				} else {
					part = trimUTF8Prefix(hdr, max(share, 0))
				}
			case multilineMapEntryCheck:
				hdr := "=== " + k + " ===\n"
				bodyLimit := share - len(hdr)
				if bodyLimit > 0 {
					if compactedBody, ok := compactCheckResultForBudget(*e.checkVal, bodyLimit); ok {
						part = hdr + compactedBody
					} else {
						part = hdr + trimPlainMultilineString(renderCheckResultFull(*e.checkVal), bodyLimit)
					}
				} else {
					part = trimUTF8Prefix(hdr, max(share, 0))
				}
			case multilineMapEntryCheckAll:
				hdr := "=== " + k + " ===\n"
				bodyLimit := share - len(hdr)
				if bodyLimit > 0 {
					if compactedBody, ok := compactCheckAllResultForBudget(*e.checkAllVal, bodyLimit); ok {
						part = hdr + compactedBody
					} else {
						part = hdr + trimPlainMultilineString(renderCheckAllResultFull(*e.checkAllVal), bodyLimit)
					}
				} else {
					part = trimUTF8Prefix(hdr, max(share, 0))
				}
			case multilineMapEntryShell:
				hdr := "=== " + k + " ===\n"
				bodyLimit := share - len(hdr)
				if bodyLimit > 0 {
					part = hdr + compactShellResultItemToBudget(-1, *e.shellVal, bodyLimit)
				} else {
					part = trimUTF8Prefix(hdr, max(share, 0))
				}
			case multilineMapEntryNestedMap:
				hdr := "=== " + k + " ===\n"
				bodyLimit := share - len(hdr)
				if bodyLimit > 0 {
					if compactedBody, ok := compactClassifiedMultilineMapForBudget(e.nestedMap, bodyLimit); ok {
						part = hdr + compactedBody
					} else {
						part = hdr + trimPlainMultilineString(renderClassifiedMultilineMapFull(e.nestedMap), bodyLimit)
					}
				} else {
					part = trimUTF8Prefix(hdr, max(share, 0))
				}
			case multilineMapEntryShellSlice:
				hdr := "=== " + k + " ===\n"
				bodyLimit := share - len(hdr)
				if bodyLimit > 0 {
					if compactedBody, _, _, ok := compactShellResultSliceForBudget(e.shellSlice, bodyLimit); ok {
						part = hdr + compactedBody
					} else {
						part = hdr + trimPlainMultilineString(renderShellResultSliceFull(e.shellSlice), bodyLimit)
					}
				} else {
					part = trimUTF8Prefix(hdr, max(share, 0))
				}
			case multilineMapEntryJobSlice:
				hdr := "=== " + k + " ===\n"
				bodyLimit := share - len(hdr)
				if bodyLimit > 0 {
					if compactedBody, _, _, ok := compactJobSummarySliceForBudget(e.jobSlice, bodyLimit); ok {
						part = hdr + compactedBody
					} else {
						part = hdr + trimPlainMultilineString(renderJobSummarySliceFull(e.jobSlice), bodyLimit)
					}
				} else {
					part = trimUTF8Prefix(hdr, max(share, 0))
				}
			default: // multilineMapEntryJSON
				prefix := k + ": "
				valLimit := max(share-len(prefix), 4)
				part = prefix + compactJSONValueToBudget(e.rawVal, valLimit, 1)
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
	used := make(map[string]bool, 8)
	text, hasText := m["text"].(string)
	if hasText {
		used["text"] = true
	}
	var file string
	if s, ok := m["path"].(string); ok && s != "" {
		file = s
		used["path"] = true
	} else if s, ok := m["file"].(string); ok && s != "" {
		file = s
		used["file"] = true
	}
	var sym string
	if s, ok := m["symbol"].(string); ok && s != "" {
		sym = s
		used["symbol"] = true
	} else if s, ok := m["caller"].(string); ok && s != "" {
		sym = s
		used["caller"] = true
	} else if s, ok := m["name"].(string); ok && s != "" {
		sym = s
		used["name"] = true
	}
	receiver, hasReceiver := m["receiver"].(string)
	if hasReceiver {
		used["receiver"] = true
	}
	label := formatFileSymbolLabel(file, receiver, sym, idx)

	meta := make([]string, 0, 4)
	startLine, hasStart := extractIntFromAny(m["startLine"])
	endLine, hasEnd := extractIntFromAny(m["endLine"])
	line, hasLine := extractIntFromAny(m["line"])
	if hasStart && hasEnd && startLine > 0 && endLine > 0 {
		meta = append(meta, fmt.Sprintf("L%d-%d", startLine, endLine))
		used["startLine"] = true
		used["endLine"] = true
	} else if hasLine && hasEnd && line > 0 && endLine > 0 {
		meta = append(meta, fmt.Sprintf("L%d-%d", line, endLine))
		used["line"] = true
		used["endLine"] = true
	} else if hasLine && line > 0 {
		meta = append(meta, fmt.Sprintf("L%d", line))
		used["line"] = true
	} else if lines, hasLines := extractIntFromAny(m["lines"]); hasLines && lines > 0 {
		meta = append(meta, fmt.Sprintf("%dL", lines))
		used["lines"] = true
	}
	if hits, ok := extractIntListFromAny(m["hitLines"]); ok {
		meta = append(meta, "hits="+hits)
		used["hitLines"] = true
	}
	if matches, ok := extractIntListFromAny(m["matches"]); ok {
		meta = append(meta, "matches="+matches)
		used["matches"] = true
	}
	if trunc, ok := m["truncated"].(bool); ok {
		used["truncated"] = true
		if trunc {
			meta = append(meta, "truncated")
		}
	}
	if exists, ok := m["exists"].(bool); ok {
		used["exists"] = true
		if !exists {
			meta = append(meta, "exists=false")
		}
	}
	if found, ok := m["found"].(bool); ok {
		used["found"] = true
		if !found {
			meta = append(meta, "found=false")
		}
	}
	if errStr, ok := m["error"].(string); ok {
		used["error"] = true
		if errStr != "" {
			meta = append(meta, "error="+marshalCompactNoEscape(errStr))
		}
	}
	if sugg, ok := m["suggestions"]; ok {
		if sugg == nil {
			used["suggestions"] = true
		} else {
			enc := marshalCompactNoEscape(sugg)
			used["suggestions"] = true
			if enc != "[]" && enc != "null" {
				meta = append(meta, "suggestions="+enc)
			}
		}
	}
	if v, ok := m["lines"]; ok && !used["lines"] {
		if n, okInt := extractIntFromAny(v); okInt && n > 0 && (used["startLine"] || used["line"]) {
			used["lines"] = true
		}
	}
	if v, ok := m["size"]; ok {
		if _, okInt := extractIntFromAny(v); okInt && hasText {
			used["size"] = true
		}
	}

	var extraKeys []string
	for k := range m {
		if used[k] {
			continue
		}
		extraKeys = append(extraKeys, k)
	}
	if len(extraKeys) > 0 {
		slices.Sort(extraKeys)
		for _, k := range extraKeys {
			meta = append(meta, k+"="+marshalCompactNoEscape(m[k]))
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
		omitEmpty := false
		if tag := f.Tag.Get("json"); tag != "" {
			if tag == "-" {
				continue
			}
			tagName, opts, _ := strings.Cut(tag, ",")
			if tagName != "" {
				name = tagName
			}
			for _, opt := range strings.Split(opts, ",") {
				if opt == "omitempty" || opt == "omitzero" {
					omitEmpty = true
				}
			}
		} else {
			name = strings.ToLower(name[:1]) + name[1:]
		}
		fv := rv.Field(i)
		if omitEmpty && fv.IsZero() && name != "exists" && name != "found" {
			continue
		}
		m[name] = fv.Interface()
	}
	return extractItemFromMap(m, idx), true
}

func probeMultilineSliceElement(elem any) (int, bool) {
	if elem == nil {
		return 0, false
	}
	switch x := elem.(type) {
	case readManyResult:
		if strings.ContainsRune(x.Text, '\n') {
			return len(x.Text), true
		}
		return 0, true
	case *readManyResult:
		if x == nil {
			return 0, false
		}
		if strings.ContainsRune(x.Text, '\n') {
			return len(x.Text), true
		}
		return 0, true
	case readFnResult:
		if strings.ContainsRune(x.Text, '\n') {
			return len(x.Text), true
		}
		return 0, true
	case *readFnResult:
		if x == nil {
			return 0, false
		}
		if strings.ContainsRune(x.Text, '\n') {
			return len(x.Text), true
		}
		return 0, true
	case grepFnEntry:
		if strings.ContainsRune(x.Text, '\n') {
			return len(x.Text), true
		}
		return 0, true
	case *grepFnEntry:
		if x == nil {
			return 0, false
		}
		if strings.ContainsRune(x.Text, '\n') {
			return len(x.Text), true
		}
		return 0, true
	case callerEntry:
		if strings.ContainsRune(x.Text, '\n') {
			return len(x.Text), true
		}
		return 0, true
	case *callerEntry:
		if x == nil {
			return 0, false
		}
		if strings.ContainsRune(x.Text, '\n') {
			return len(x.Text), true
		}
		return 0, true
	case map[string]any:
		if x == nil {
			return 0, false
		}
		if txt, ok := x["text"].(string); ok && strings.ContainsRune(txt, '\n') {
			return len(txt), true
		}
		return 0, true
	case bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return 0, false
	default:
		rv := reflect.ValueOf(elem)
		if rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				return 0, false
			}
			rv = rv.Elem()
		}
		if rv.Kind() != reflect.Struct {
			return 0, false
		}
		f := rv.FieldByName("Text")
		if f.IsValid() && f.Kind() == reflect.String {
			s := f.String()
			if strings.ContainsRune(s, '\n') {
				return len(s), true
			}
		}
		return 0, true
	}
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
	case []callerEntry:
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
			items[i] = extractItemFromCaller(s[i], i)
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
		mlBytes := 0
		for _, elem := range s {
			n, ok := probeMultilineSliceElement(elem)
			if !ok {
				return nil, false
			}
			mlBytes += n
		}
		if mlBytes < 120 {
			return nil, false
		}
		items := make([]multilineSliceItem, len(s))
		for i, elem := range s {
			item, ok := extractMultilineSliceElement(elem, i)
			if !ok {
				return nil, false
			}
			items[i] = item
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
	mlBytes := 0
	for i := range n {
		nBytes, ok := probeMultilineSliceElement(rv.Index(i).Interface())
		if !ok {
			return nil, false
		}
		mlBytes += nBytes
	}
	if mlBytes < 120 {
		return nil, false
	}
	items := make([]multilineSliceItem, n)
	for i := range n {
		item, ok := extractMultilineSliceElement(rv.Index(i).Interface(), i)
		if !ok {
			return nil, false
		}
		items[i] = item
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

func writeCompactedSliceFooter(b *strings.Builder, outputID string, shown, origLen, shownItems, totalItems int, itemTruncated bool, hintSuffix string) {
	b.WriteString("[result truncated: showed ")
	appendInt(b, int64(shown))
	b.WriteByte('/')
	appendInt(b, int64(origLen))
	b.WriteString(" bytes (")
	if shownItems >= totalItems {
		if itemTruncated {
			if totalItems == 1 {
				b.WriteString("1 item, truncated)")
			} else {
				appendInt(b, int64(totalItems))
				b.WriteString(" items, truncated)")
			}
		} else if totalItems == 1 {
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

type searchSliceKind uint8

const (
	searchSliceNone searchSliceKind = iota
	searchSliceSymbols
	searchSliceGrep
	searchSliceGrepMany
	searchSliceCallers
	searchSliceFindSymbol
	searchSliceZipEntries
	searchSliceZipGrep
	searchSliceEditFiles
	searchSliceEditResults
)

type editFileItem struct {
	File        string
	Occurrences int
	Error       string
}

type editResultItem struct {
	File            string
	Ok              bool
	Changed         bool
	DryRun          bool
	Occurrences     int
	HasOccurrences  bool
	EditsApplied    int
	HasEditsApplied bool
	StartLine       int
	EndLine         int
	HasLineRange    bool
	Error           string
}

type searchSymbolItem struct {
	Name      string
	Kind      string
	Receiver  string
	Signature string
	Line      int
	EndLine   int
}

type searchSlice struct {
	kind        searchSliceKind
	symbols     []searchSymbolItem
	grep        []grepHit
	grepMany    []grepManyResult
	callers     []callerEntry
	findSymbol  []symHit
	zipEntries  []zipEntryInfo
	editFiles   []editFileItem
	editResults []editResultItem
}

const maxExactFloat64Int = 1<<53 - 1

func extractExactIntFromAny(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		if x < math.MinInt || x > math.MaxInt {
			return 0, false
		}
		return int(x), true
	case int32:
		return int(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x || x < -maxExactFloat64Int || x > maxExactFloat64Int {
			return 0, false
		}
		i64 := int64(x)
		if i64 < math.MinInt || i64 > math.MaxInt {
			return 0, false
		}
		return int(i64), true
	case float32:
		xf := float64(x)
		if math.IsNaN(xf) || math.IsInf(xf, 0) || math.Trunc(xf) != xf || xf < -(1<<24-1) || xf > (1<<24-1) {
			return 0, false
		}
		i64 := int64(xf)
		if i64 < math.MinInt || i64 > math.MaxInt {
			return 0, false
		}
		return int(i64), true
	default:
		return 0, false
	}
}

func extractExactUint64FromAny(v any) (uint64, bool) {
	switch x := v.(type) {
	case uint64:
		return x, true
	case uint:
		return uint64(x), true
	case uint32:
		return uint64(x), true
	case uint16:
		return uint64(x), true
	case uint8:
		return uint64(x), true
	case int:
		if x < 0 {
			return 0, false
		}
		return uint64(x), true
	case int64:
		if x < 0 {
			return 0, false
		}
		return uint64(x), true
	case int32:
		if x < 0 {
			return 0, false
		}
		return uint64(x), true
	case int16:
		if x < 0 {
			return 0, false
		}
		return uint64(x), true
	case int8:
		if x < 0 {
			return 0, false
		}
		return uint64(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x || x < 0 || x > maxExactFloat64Int {
			return 0, false
		}
		return uint64(x), true
	case float32:
		xf := float64(x)
		if math.IsNaN(xf) || math.IsInf(xf, 0) || math.Trunc(xf) != xf || xf < 0 || xf > (1<<24-1) {
			return 0, false
		}
		return uint64(xf), true
	default:
		return 0, false
	}
}

func extractExactIntSliceFromAny(v any) ([]int, bool) {
	switch x := v.(type) {
	case []int:
		return x, true
	case []any:
		nums := make([]int, len(x))
		for i, elem := range x {
			n, ok := extractExactIntFromAny(elem)
			if !ok {
				return nil, false
			}
			nums[i] = n
		}
		return nums, true
	default:
		return nil, false
	}
}

func extractExactStringSliceFromAny(v any) ([]string, bool) {
	switch x := v.(type) {
	case []string:
		return x, true
	case []any:
		strs := make([]string, len(x))
		for i, elem := range x {
			s, ok := elem.(string)
			if !ok {
				return nil, false
			}
			strs[i] = s
		}
		return strs, true
	default:
		return nil, false
	}
}

func extractSymbolMapItem(m map[string]any) (searchSymbolItem, bool) {
	if m == nil || len(m) < 4 || len(m) > 6 {
		return searchSymbolItem{}, false
	}
	var item searchSymbolItem
	var hasName, hasKind, hasLine, hasEndLine bool
	for k, v := range m {
		switch k {
		case "name":
			s, ok := v.(string)
			if !ok {
				return searchSymbolItem{}, false
			}
			item.Name = s
			hasName = true
		case "kind":
			s, ok := v.(string)
			if !ok {
				return searchSymbolItem{}, false
			}
			item.Kind = s
			hasKind = true
		case "line":
			n, ok := extractExactIntFromAny(v)
			if !ok {
				return searchSymbolItem{}, false
			}
			item.Line = n
			hasLine = true
		case "endLine":
			n, ok := extractExactIntFromAny(v)
			if !ok {
				return searchSymbolItem{}, false
			}
			item.EndLine = n
			hasEndLine = true
		case "receiver":
			s, ok := v.(string)
			if !ok {
				return searchSymbolItem{}, false
			}
			item.Receiver = s
		case "signature":
			s, ok := v.(string)
			if !ok {
				return searchSymbolItem{}, false
			}
			item.Signature = s
		default:
			return searchSymbolItem{}, false
		}
	}
	if !hasName || !hasKind || !hasLine || !hasEndLine {
		return searchSymbolItem{}, false
	}
	return item, true
}

func extractGrepMapItem(m map[string]any) (grepHit, bool) {
	if len(m) != 3 {
		return grepHit{}, false
	}
	file, okFile := m["file"].(string)
	line, okLine := extractExactIntFromAny(m["line"])
	text, okText := m["text"].(string)
	if !okFile || !okLine || !okText || strings.ContainsRune(text, '\n') {
		return grepHit{}, false
	}
	return grepHit{File: file, Line: line, Text: text}, true
}

func extractZipEntryMapItem(m map[string]any) (zipEntryInfo, bool) {
	if len(m) != 4 {
		return zipEntryInfo{}, false
	}
	name, okName := m["name"].(string)
	size, okSize := extractExactUint64FromAny(m["size"])
	compressedSize, okComp := extractExactUint64FromAny(m["compressedSize"])
	isDir, okDir := m["isDir"].(bool)
	if !okName || !okSize || !okComp || !okDir {
		return zipEntryInfo{}, false
	}
	return zipEntryInfo{
		Name:           name,
		Size:           size,
		CompressedSize: compressedSize,
		IsDir:          isDir,
	}, true
}

func extractZipGrepMapItem(m map[string]any) (grepHit, bool) {
	if len(m) != 3 {
		return grepHit{}, false
	}
	entry, okEntry := m["entry"].(string)
	line, okLine := extractExactIntFromAny(m["line"])
	text, okText := m["text"].(string)
	if !okEntry || !okLine || !okText || hasPlainTextNewline(entry) || hasPlainTextNewline(text) {
		return grepHit{}, false
	}
	return grepHit{File: entry, Line: line, Text: text}, true
}

func extractEditFileMapItem(m map[string]any) (editFileItem, bool) {
	if len(m) != 2 && len(m) != 3 {
		return editFileItem{}, false
	}
	file, okFile := m["file"].(string)
	occ, okOcc := extractExactIntFromAny(m["occurrences"])
	if !okFile || !okOcc {
		return editFileItem{}, false
	}
	if len(m) == 3 {
		errMsg, okErr := m["error"].(string)
		if !okErr {
			return editFileItem{}, false
		}
		return editFileItem{File: file, Occurrences: occ, Error: errMsg}, true
	}
	return editFileItem{File: file, Occurrences: occ}, true
}

func extractEditResultMapItem(m map[string]any) (editResultItem, bool) {
	if len(m) < 4 || len(m) > 7 {
		return editResultItem{}, false
	}
	var item editResultItem
	var hasFile, hasOk, hasChanged, hasDryRun, hasStart, hasEnd bool
	for k, v := range m {
		switch k {
		case "file":
			s, ok := v.(string)
			if !ok || s == "" {
				return editResultItem{}, false
			}
			item.File = s
			hasFile = true
		case "ok":
			b, ok := v.(bool)
			if !ok {
				return editResultItem{}, false
			}
			item.Ok = b
			hasOk = true
		case "changed":
			b, ok := v.(bool)
			if !ok {
				return editResultItem{}, false
			}
			item.Changed = b
			hasChanged = true
		case "dryRun":
			b, ok := v.(bool)
			if !ok {
				return editResultItem{}, false
			}
			item.DryRun = b
			hasDryRun = true
		case "occurrences":
			n, ok := extractExactIntFromAny(v)
			if !ok {
				return editResultItem{}, false
			}
			item.Occurrences = n
			item.HasOccurrences = true
		case "editsApplied":
			n, ok := extractExactIntFromAny(v)
			if !ok {
				return editResultItem{}, false
			}
			item.EditsApplied = n
			item.HasEditsApplied = true
		case "startLine":
			n, ok := extractExactIntFromAny(v)
			if !ok {
				return editResultItem{}, false
			}
			item.StartLine = n
			hasStart = true
		case "endLine":
			n, ok := extractExactIntFromAny(v)
			if !ok {
				return editResultItem{}, false
			}
			item.EndLine = n
			hasEnd = true
		case "error":
			s, ok := v.(string)
			if !ok {
				return editResultItem{}, false
			}
			item.Error = s
		default:
			return editResultItem{}, false
		}
	}
	if !hasFile || !hasOk || !hasChanged || !hasDryRun {
		return editResultItem{}, false
	}
	if hasStart != hasEnd {
		return editResultItem{}, false
	}
	if hasStart {
		item.HasLineRange = true
	}
	if item.HasOccurrences && item.HasLineRange {
		return editResultItem{}, false
	}
	if item.Changed && !item.HasOccurrences && !item.HasLineRange {
		return editResultItem{}, false
	}
	return item, true
}

func extractGrepManyHitsFromAny(v any) ([]grepManyHit, bool) {
	switch x := v.(type) {
	case nil:
		return nil, false
	case []grepManyHit:
		for i := range x {
			if strings.ContainsRune(x[i].Text, '\n') {
				return nil, false
			}
		}
		return x, true
	case []grepHit:
		out := make([]grepManyHit, len(x))
		for i := range x {
			if strings.ContainsRune(x[i].Text, '\n') {
				return nil, false
			}
			out[i] = grepManyHit{File: x[i].File, Line: x[i].Line, Text: x[i].Text}
		}
		return out, true
	case []map[string]any:
		out := make([]grepManyHit, len(x))
		for i, m := range x {
			h, ok := extractGrepMapItem(m)
			if !ok {
				return nil, false
			}
			out[i] = grepManyHit{File: h.File, Line: h.Line, Text: h.Text}
		}
		return out, true
	case []any:
		out := make([]grepManyHit, len(x))
		for i, elem := range x {
			switch h := elem.(type) {
			case grepManyHit:
				if strings.ContainsRune(h.Text, '\n') {
					return nil, false
				}
				out[i] = h
			case *grepManyHit:
				if h == nil || strings.ContainsRune(h.Text, '\n') {
					return nil, false
				}
				out[i] = *h
			case grepHit:
				if strings.ContainsRune(h.Text, '\n') {
					return nil, false
				}
				out[i] = grepManyHit{File: h.File, Line: h.Line, Text: h.Text}
			case *grepHit:
				if h == nil || strings.ContainsRune(h.Text, '\n') {
					return nil, false
				}
				out[i] = grepManyHit{File: h.File, Line: h.Line, Text: h.Text}
			case map[string]any:
				gh, ok := extractGrepMapItem(h)
				if !ok {
					return nil, false
				}
				out[i] = grepManyHit{File: gh.File, Line: gh.Line, Text: gh.Text}
			default:
				return nil, false
			}
		}
		return out, true
	default:
		return nil, false
	}
}

func extractGrepManyMapItem(m map[string]any) (grepManyResult, bool) {
	if m == nil || len(m) < 3 || len(m) > 6 {
		return grepManyResult{}, false
	}
	var r grepManyResult
	var hasPattern, hasCount, hasHits bool
	for k, v := range m {
		switch k {
		case "pattern":
			s, ok := v.(string)
			if !ok {
				return grepManyResult{}, false
			}
			r.Pattern = s
			hasPattern = true
		case "name":
			s, ok := v.(string)
			if !ok {
				return grepManyResult{}, false
			}
			r.Name = s
		case "count":
			n, ok := extractExactIntFromAny(v)
			if !ok {
				return grepManyResult{}, false
			}
			r.Count = n
			hasCount = true
		case "truncated":
			b, ok := v.(bool)
			if !ok {
				return grepManyResult{}, false
			}
			r.Truncated = b
		case "skippedLargeFiles":
			n, ok := extractExactIntFromAny(v)
			if !ok {
				return grepManyResult{}, false
			}
			r.SkippedLargeFiles = n
		case "hits":
			hits, ok := extractGrepManyHitsFromAny(v)
			if !ok {
				return grepManyResult{}, false
			}
			r.Hits = hits
			hasHits = true
		default:
			return grepManyResult{}, false
		}
	}
	if !hasPattern || !hasCount || !hasHits {
		return grepManyResult{}, false
	}
	return r, true
}

func extractCallerMapItem(m map[string]any) (callerEntry, bool) {
	if m == nil || len(m) < 6 || len(m) > 8 {
		return callerEntry{}, false
	}
	var c callerEntry
	var hasFile, hasCaller, hasStart, hasEnd, hasHitLines, hasSnippets bool
	for k, v := range m {
		switch k {
		case "file":
			s, ok := v.(string)
			if !ok {
				return callerEntry{}, false
			}
			c.File = s
			hasFile = true
		case "caller":
			s, ok := v.(string)
			if !ok {
				return callerEntry{}, false
			}
			c.Caller = s
			hasCaller = true
		case "receiver":
			s, ok := v.(string)
			if !ok {
				return callerEntry{}, false
			}
			c.Receiver = s
		case "startLine":
			n, ok := extractExactIntFromAny(v)
			if !ok {
				return callerEntry{}, false
			}
			c.StartLine = n
			hasStart = true
		case "endLine":
			n, ok := extractExactIntFromAny(v)
			if !ok {
				return callerEntry{}, false
			}
			c.EndLine = n
			hasEnd = true
		case "hitLines":
			hl, ok := extractExactIntSliceFromAny(v)
			if !ok {
				return callerEntry{}, false
			}
			c.HitLines = hl
			hasHitLines = true
		case "snippets":
			sn, ok := extractExactStringSliceFromAny(v)
			if !ok {
				return callerEntry{}, false
			}
			c.Snippets = sn
			hasSnippets = true
		case "text":
			s, ok := v.(string)
			if !ok || s != "" {
				return callerEntry{}, false
			}
		default:
			return callerEntry{}, false
		}
	}
	if !hasFile || !hasCaller || !hasStart || !hasEnd || !hasHitLines || !hasSnippets {
		return callerEntry{}, false
	}
	return c, true
}

func extractFindSymbolMapItem(m map[string]any) (symHit, bool) {
	if m == nil || len(m) < 5 || len(m) > 9 {
		return symHit{}, false
	}
	var h symHit
	var hasFile, hasName, hasKind, hasLine, hasEndLine bool
	for k, v := range m {
		switch k {
		case "file":
			s, ok := v.(string)
			if !ok {
				return symHit{}, false
			}
			h.File = s
			hasFile = true
		case "name":
			s, ok := v.(string)
			if !ok {
				return symHit{}, false
			}
			h.Name = s
			hasName = true
		case "kind":
			s, ok := v.(string)
			if !ok {
				return symHit{}, false
			}
			h.Kind = s
			hasKind = true
		case "receiver":
			s, ok := v.(string)
			if !ok {
				return symHit{}, false
			}
			h.Receiver = s
		case "signature":
			s, ok := v.(string)
			if !ok {
				return symHit{}, false
			}
			h.Signature = s
		case "line":
			n, ok := extractExactIntFromAny(v)
			if !ok {
				return symHit{}, false
			}
			h.Line = n
			hasLine = true
		case "endLine":
			n, ok := extractExactIntFromAny(v)
			if !ok {
				return symHit{}, false
			}
			h.EndLine = n
			hasEndLine = true
		case "truncated":
			b, ok := v.(bool)
			if !ok {
				return symHit{}, false
			}
			h.Truncated = b
		case "text":
			s, ok := v.(string)
			if !ok || s != "" {
				return symHit{}, false
			}
		default:
			return symHit{}, false
		}
	}
	if !hasFile || !hasName || !hasKind || !hasLine || !hasEndLine {
		return symHit{}, false
	}
	return h, true
}

func detectMapSearchSliceKind(m map[string]any) searchSliceKind {
	if m == nil {
		return searchSliceNone
	}
	if _, ok := m["pattern"]; ok {
		return searchSliceGrepMany
	}
	if _, ok := m["caller"]; ok {
		return searchSliceCallers
	}
	if _, ok := m["file"]; ok {
		if _, hasKind := m["kind"]; hasKind {
			return searchSliceFindSymbol
		}
		if _, hasText := m["text"]; hasText {
			return searchSliceGrep
		}
		if _, hasOk := m["ok"]; hasOk {
			if _, hasChanged := m["changed"]; hasChanged {
				if _, hasDryRun := m["dryRun"]; hasDryRun {
					return searchSliceEditResults
				}
			}
		}
		if _, hasOcc := m["occurrences"]; hasOcc {
			return searchSliceEditFiles
		}
		return searchSliceNone
	}
	if _, ok := m["entry"]; ok {
		if _, hasText := m["text"]; hasText {
			return searchSliceZipGrep
		}
		return searchSliceNone
	}
	if _, hasCompressed := m["compressedSize"]; hasCompressed {
		return searchSliceZipEntries
	}
	if _, hasKind := m["kind"]; hasKind {
		return searchSliceSymbols
	}
	return searchSliceNone
}

func extractSearchSliceFromMaps(maps []map[string]any) (searchSlice, bool) {
	if len(maps) == 0 {
		return searchSlice{}, false
	}
	switch detectMapSearchSliceKind(maps[0]) {
	case searchSliceSymbols:
		first, ok := extractSymbolMapItem(maps[0])
		if !ok {
			return searchSlice{}, false
		}
		out := make([]searchSymbolItem, len(maps))
		out[0] = first
		for i := 1; i < len(maps); i++ {
			item, ok := extractSymbolMapItem(maps[i])
			if !ok {
				return searchSlice{}, false
			}
			out[i] = item
		}
		return searchSlice{kind: searchSliceSymbols, symbols: out}, true
	case searchSliceGrep:
		first, ok := extractGrepMapItem(maps[0])
		if !ok {
			return searchSlice{}, false
		}
		out := make([]grepHit, len(maps))
		out[0] = first
		for i := 1; i < len(maps); i++ {
			item, ok := extractGrepMapItem(maps[i])
			if !ok {
				return searchSlice{}, false
			}
			out[i] = item
		}
		return searchSlice{kind: searchSliceGrep, grep: out}, true
	case searchSliceGrepMany:
		first, ok := extractGrepManyMapItem(maps[0])
		if !ok {
			return searchSlice{}, false
		}
		out := make([]grepManyResult, len(maps))
		out[0] = first
		for i := 1; i < len(maps); i++ {
			item, ok := extractGrepManyMapItem(maps[i])
			if !ok {
				return searchSlice{}, false
			}
			out[i] = item
		}
		return searchSlice{kind: searchSliceGrepMany, grepMany: out}, true
	case searchSliceCallers:
		first, ok := extractCallerMapItem(maps[0])
		if !ok {
			return searchSlice{}, false
		}
		out := make([]callerEntry, len(maps))
		out[0] = first
		for i := 1; i < len(maps); i++ {
			item, ok := extractCallerMapItem(maps[i])
			if !ok {
				return searchSlice{}, false
			}
			out[i] = item
		}
		return searchSlice{kind: searchSliceCallers, callers: out}, true
	case searchSliceFindSymbol:
		first, ok := extractFindSymbolMapItem(maps[0])
		if !ok {
			return searchSlice{}, false
		}
		out := make([]symHit, len(maps))
		out[0] = first
		for i := 1; i < len(maps); i++ {
			item, ok := extractFindSymbolMapItem(maps[i])
			if !ok {
				return searchSlice{}, false
			}
			out[i] = item
		}
		return searchSlice{kind: searchSliceFindSymbol, findSymbol: out}, true
	case searchSliceZipEntries:
		first, ok := extractZipEntryMapItem(maps[0])
		if !ok {
			return searchSlice{}, false
		}
		out := make([]zipEntryInfo, len(maps))
		out[0] = first
		for i := 1; i < len(maps); i++ {
			item, ok := extractZipEntryMapItem(maps[i])
			if !ok {
				return searchSlice{}, false
			}
			out[i] = item
		}
		return searchSlice{kind: searchSliceZipEntries, zipEntries: out}, true
	case searchSliceZipGrep:
		first, ok := extractZipGrepMapItem(maps[0])
		if !ok {
			return searchSlice{}, false
		}
		out := make([]grepHit, len(maps))
		out[0] = first
		for i := 1; i < len(maps); i++ {
			item, ok := extractZipGrepMapItem(maps[i])
			if !ok {
				return searchSlice{}, false
			}
			out[i] = item
		}
		return searchSlice{kind: searchSliceZipGrep, grep: out}, true
	case searchSliceEditFiles:
		first, ok := extractEditFileMapItem(maps[0])
		if !ok {
			return searchSlice{}, false
		}
		out := make([]editFileItem, len(maps))
		out[0] = first
		for i := 1; i < len(maps); i++ {
			item, ok := extractEditFileMapItem(maps[i])
			if !ok {
				return searchSlice{}, false
			}
			out[i] = item
		}
		return searchSlice{kind: searchSliceEditFiles, editFiles: out}, true
	case searchSliceEditResults:
		first, ok := extractEditResultMapItem(maps[0])
		if !ok {
			return searchSlice{}, false
		}
		out := make([]editResultItem, len(maps))
		out[0] = first
		for i := 1; i < len(maps); i++ {
			item, ok := extractEditResultMapItem(maps[i])
			if !ok {
				return searchSlice{}, false
			}
			out[i] = item
		}
		return searchSlice{kind: searchSliceEditResults, editResults: out}, true
	default:
		return searchSlice{}, false
	}
}

func hasPlainTextNewline(s string) bool {
	return strings.ContainsAny(s, "\r\n")
}

func isValidSearchSlice(ss searchSlice) bool {
	switch ss.kind {
	case searchSliceGrep, searchSliceZipGrep:
		for _, h := range ss.grep {
			if hasPlainTextNewline(h.File) || hasPlainTextNewline(h.Text) {
				return false
			}
		}
	case searchSliceZipEntries:
		for _, e := range ss.zipEntries {
			if hasPlainTextNewline(e.Name) {
				return false
			}
		}
	case searchSliceSymbols:
		for _, s := range ss.symbols {
			if hasPlainTextNewline(s.Name) || hasPlainTextNewline(s.Kind) || hasPlainTextNewline(s.Receiver) || hasPlainTextNewline(s.Signature) {
				return false
			}
		}
	case searchSliceGrepMany:
		for _, r := range ss.grepMany {
			if hasPlainTextNewline(r.Pattern) || hasPlainTextNewline(r.Name) {
				return false
			}
			for _, h := range r.Hits {
				if hasPlainTextNewline(h.File) || hasPlainTextNewline(h.Text) {
					return false
				}
			}
		}
	case searchSliceCallers:
		for _, c := range ss.callers {
			if hasPlainTextNewline(c.File) || hasPlainTextNewline(c.Receiver) || hasPlainTextNewline(c.Caller) {
				return false
			}
			for _, sn := range c.Snippets {
				if hasPlainTextNewline(sn) {
					return false
				}
			}
		}
	case searchSliceFindSymbol:
		for _, h := range ss.findSymbol {
			if hasPlainTextNewline(h.File) || hasPlainTextNewline(h.Name) || hasPlainTextNewline(h.Kind) || hasPlainTextNewline(h.Receiver) || hasPlainTextNewline(h.Signature) {
				return false
			}
		}
	case searchSliceEditFiles:
		for _, e := range ss.editFiles {
			if hasPlainTextNewline(e.File) || hasPlainTextNewline(e.Error) {
				return false
			}
		}
	case searchSliceEditResults:
		for _, e := range ss.editResults {
			if hasPlainTextNewline(e.File) || hasPlainTextNewline(e.Error) {
				return false
			}
		}
	}
	return true
}

func extractSearchSlice(v any) (searchSlice, bool) {
	ss, ok := extractSearchSliceUnchecked(v)
	if !ok || !isValidSearchSlice(ss) {
		return searchSlice{}, false
	}
	return ss, true
}

func symbolInfoToSearchItem(s symbolInfo) searchSymbolItem {
	return searchSymbolItem{
		Name:      s.Name,
		Kind:      s.Kind,
		Receiver:  s.Receiver,
		Signature: s.Signature,
		Line:      s.Line,
		EndLine:   s.EndLine,
	}
}

func extractSearchSliceUnchecked(v any) (searchSlice, bool) {
	if v == nil {
		return searchSlice{}, false
	}
	switch s := v.(type) {
	case []symbolInfo:
		if len(s) == 0 {
			return searchSlice{}, false
		}
		out := make([]searchSymbolItem, len(s))
		for i := range s {
			out[i] = symbolInfoToSearchItem(s[i])
		}
		return searchSlice{kind: searchSliceSymbols, symbols: out}, true
	case []*symbolInfo:
		if len(s) == 0 {
			return searchSlice{}, false
		}
		out := make([]searchSymbolItem, len(s))
		for i, sym := range s {
			if sym == nil {
				return searchSlice{}, false
			}
			out[i] = symbolInfoToSearchItem(*sym)
		}
		return searchSlice{kind: searchSliceSymbols, symbols: out}, true
	case []grepHit:
		if len(s) == 0 {
			return searchSlice{}, false
		}
		for i := range s {
			if strings.ContainsRune(s[i].Text, '\n') {
				return searchSlice{}, false
			}
		}
		return searchSlice{kind: searchSliceGrep, grep: s}, true
	case []*grepHit:
		if len(s) == 0 {
			return searchSlice{}, false
		}
		out := make([]grepHit, len(s))
		for i, h := range s {
			if h == nil || strings.ContainsRune(h.Text, '\n') {
				return searchSlice{}, false
			}
			out[i] = *h
		}
		return searchSlice{kind: searchSliceGrep, grep: out}, true
	case []grepManyResult:
		if len(s) == 0 {
			return searchSlice{}, false
		}
		for i := range s {
			for j := range s[i].Hits {
				if strings.ContainsRune(s[i].Hits[j].Text, '\n') {
					return searchSlice{}, false
				}
			}
		}
		return searchSlice{kind: searchSliceGrepMany, grepMany: s}, true
	case []*grepManyResult:
		if len(s) == 0 {
			return searchSlice{}, false
		}
		out := make([]grepManyResult, len(s))
		for i, r := range s {
			if r == nil {
				return searchSlice{}, false
			}
			for j := range r.Hits {
				if strings.ContainsRune(r.Hits[j].Text, '\n') {
					return searchSlice{}, false
				}
			}
			out[i] = *r
		}
		return searchSlice{kind: searchSliceGrepMany, grepMany: out}, true
	case []*callerEntry:
		if len(s) == 0 {
			return searchSlice{}, false
		}
		out := make([]callerEntry, len(s))
		for i, c := range s {
			if c == nil || c.Text != "" {
				return searchSlice{}, false
			}
			out[i] = *c
		}
		return searchSlice{kind: searchSliceCallers, callers: out}, true
	case []callerEntry:
		if len(s) == 0 {
			return searchSlice{}, false
		}
		for i := range s {
			if s[i].Text != "" {
				return searchSlice{}, false
			}
		}
		return searchSlice{kind: searchSliceCallers, callers: s}, true
	case []symHit:
		if len(s) == 0 {
			return searchSlice{}, false
		}
		for i := range s {
			if s[i].Text != "" {
				return searchSlice{}, false
			}
		}
		return searchSlice{kind: searchSliceFindSymbol, findSymbol: s}, true
	case []*symHit:
		if len(s) == 0 {
			return searchSlice{}, false
		}
		out := make([]symHit, len(s))
		for i, h := range s {
			if h == nil || h.Text != "" {
				return searchSlice{}, false
			}
			out[i] = *h
		}
		return searchSlice{kind: searchSliceFindSymbol, findSymbol: out}, true
	case []zipEntryInfo:
		if len(s) == 0 {
			return searchSlice{}, false
		}
		return searchSlice{kind: searchSliceZipEntries, zipEntries: s}, true
	case []*zipEntryInfo:
		if len(s) == 0 {
			return searchSlice{}, false
		}
		out := make([]zipEntryInfo, len(s))
		for i, e := range s {
			if e == nil {
				return searchSlice{}, false
			}
			out[i] = *e
		}
		return searchSlice{kind: searchSliceZipEntries, zipEntries: out}, true
	case []zipGrepHit:
		if len(s) == 0 {
			return searchSlice{}, false
		}
		out := make([]grepHit, len(s))
		for i := range s {
			if hasPlainTextNewline(s[i].Entry) || hasPlainTextNewline(s[i].Text) {
				return searchSlice{}, false
			}
			out[i] = grepHit{File: s[i].Entry, Line: s[i].Line, Text: s[i].Text}
		}
		return searchSlice{kind: searchSliceZipGrep, grep: out}, true
	case []*zipGrepHit:
		if len(s) == 0 {
			return searchSlice{}, false
		}
		out := make([]grepHit, len(s))
		for i, h := range s {
			if h == nil || hasPlainTextNewline(h.Entry) || hasPlainTextNewline(h.Text) {
				return searchSlice{}, false
			}
			out[i] = grepHit{File: h.Entry, Line: h.Line, Text: h.Text}
		}
		return searchSlice{kind: searchSliceZipGrep, grep: out}, true
	case []map[string]any:
		return extractSearchSliceFromMaps(s)
	case []any:
		if len(s) == 0 {
			return searchSlice{}, false
		}
		switch first := s[0].(type) {
		case symbolInfo, *symbolInfo:
			out := make([]searchSymbolItem, len(s))
			for i, elem := range s {
				switch sym := elem.(type) {
				case symbolInfo:
					out[i] = symbolInfoToSearchItem(sym)
				case *symbolInfo:
					if sym == nil {
						return searchSlice{}, false
					}
					out[i] = symbolInfoToSearchItem(*sym)
				case map[string]any:
					item, ok := extractSymbolMapItem(sym)
					if !ok {
						return searchSlice{}, false
					}
					out[i] = item
				default:
					return searchSlice{}, false
				}
			}
			return searchSlice{kind: searchSliceSymbols, symbols: out}, true
		case grepHit, *grepHit:
			out := make([]grepHit, len(s))
			for i, elem := range s {
				switch h := elem.(type) {
				case grepHit:
					if strings.ContainsRune(h.Text, '\n') {
						return searchSlice{}, false
					}
					out[i] = h
				case *grepHit:
					if h == nil || strings.ContainsRune(h.Text, '\n') {
						return searchSlice{}, false
					}
					out[i] = *h
				case map[string]any:
					gh, ok := extractGrepMapItem(h)
					if !ok {
						return searchSlice{}, false
					}
					out[i] = gh
				default:
					return searchSlice{}, false
				}
			}
			return searchSlice{kind: searchSliceGrep, grep: out}, true
		case grepManyResult, *grepManyResult:
			out := make([]grepManyResult, len(s))
			for i, elem := range s {
				switch r := elem.(type) {
				case grepManyResult:
					for j := range r.Hits {
						if strings.ContainsRune(r.Hits[j].Text, '\n') {
							return searchSlice{}, false
						}
					}
					out[i] = r
				case *grepManyResult:
					if r == nil {
						return searchSlice{}, false
					}
					for j := range r.Hits {
						if strings.ContainsRune(r.Hits[j].Text, '\n') {
							return searchSlice{}, false
						}
					}
					out[i] = *r
				case map[string]any:
					gm, ok := extractGrepManyMapItem(r)
					if !ok {
						return searchSlice{}, false
					}
					out[i] = gm
				default:
					return searchSlice{}, false
				}
			}
			return searchSlice{kind: searchSliceGrepMany, grepMany: out}, true
		case *callerEntry, callerEntry:
			out := make([]callerEntry, len(s))
			for i, elem := range s {
				switch c := elem.(type) {
				case *callerEntry:
					if c == nil || c.Text != "" {
						return searchSlice{}, false
					}
					out[i] = *c
				case callerEntry:
					if c.Text != "" {
						return searchSlice{}, false
					}
					out[i] = c
				case map[string]any:
					ce, ok := extractCallerMapItem(c)
					if !ok {
						return searchSlice{}, false
					}
					out[i] = ce
				default:
					return searchSlice{}, false
				}
			}
			return searchSlice{kind: searchSliceCallers, callers: out}, true
		case symHit, *symHit:
			out := make([]symHit, len(s))
			for i, elem := range s {
				switch h := elem.(type) {
				case symHit:
					if h.Text != "" {
						return searchSlice{}, false
					}
					out[i] = h
				case *symHit:
					if h == nil || h.Text != "" {
						return searchSlice{}, false
					}
					out[i] = *h
				case map[string]any:
					sh, ok := extractFindSymbolMapItem(h)
					if !ok {
						return searchSlice{}, false
					}
					out[i] = sh
				default:
					return searchSlice{}, false
				}
			}
			return searchSlice{kind: searchSliceFindSymbol, findSymbol: out}, true
		case zipEntryInfo, *zipEntryInfo:
			out := make([]zipEntryInfo, len(s))
			for i, elem := range s {
				switch e := elem.(type) {
				case zipEntryInfo:
					out[i] = e
				case *zipEntryInfo:
					if e == nil {
						return searchSlice{}, false
					}
					out[i] = *e
				case map[string]any:
					ze, ok := extractZipEntryMapItem(e)
					if !ok {
						return searchSlice{}, false
					}
					out[i] = ze
				default:
					return searchSlice{}, false
				}
			}
			return searchSlice{kind: searchSliceZipEntries, zipEntries: out}, true
		case zipGrepHit, *zipGrepHit:
			out := make([]grepHit, len(s))
			for i, elem := range s {
				switch h := elem.(type) {
				case zipGrepHit:
					if hasPlainTextNewline(h.Entry) || hasPlainTextNewline(h.Text) {
						return searchSlice{}, false
					}
					out[i] = grepHit{File: h.Entry, Line: h.Line, Text: h.Text}
				case *zipGrepHit:
					if h == nil || hasPlainTextNewline(h.Entry) || hasPlainTextNewline(h.Text) {
						return searchSlice{}, false
					}
					out[i] = grepHit{File: h.Entry, Line: h.Line, Text: h.Text}
				case map[string]any:
					gh, ok := extractZipGrepMapItem(h)
					if !ok {
						return searchSlice{}, false
					}
					out[i] = gh
				default:
					return searchSlice{}, false
				}
			}
			return searchSlice{kind: searchSliceZipGrep, grep: out}, true
		case map[string]any:
			switch detectMapSearchSliceKind(first) {
			case searchSliceSymbols:
				firstItem, ok := extractSymbolMapItem(first)
				if !ok {
					return searchSlice{}, false
				}
				out := make([]searchSymbolItem, len(s))
				out[0] = firstItem
				for i := 1; i < len(s); i++ {
					switch sym := s[i].(type) {
					case map[string]any:
						item, ok := extractSymbolMapItem(sym)
						if !ok {
							return searchSlice{}, false
						}
						out[i] = item
					case symbolInfo:
						out[i] = symbolInfoToSearchItem(sym)
					case *symbolInfo:
						if sym == nil {
							return searchSlice{}, false
						}
						out[i] = symbolInfoToSearchItem(*sym)
					default:
						return searchSlice{}, false
					}
				}
				return searchSlice{kind: searchSliceSymbols, symbols: out}, true
			case searchSliceGrep:
				firstItem, ok := extractGrepMapItem(first)
				if !ok {
					return searchSlice{}, false
				}
				out := make([]grepHit, len(s))
				out[0] = firstItem
				for i := 1; i < len(s); i++ {
					switch h := s[i].(type) {
					case map[string]any:
						gh, ok := extractGrepMapItem(h)
						if !ok {
							return searchSlice{}, false
						}
						out[i] = gh
					case grepHit:
						if strings.ContainsRune(h.Text, '\n') {
							return searchSlice{}, false
						}
						out[i] = h
					case *grepHit:
						if h == nil || strings.ContainsRune(h.Text, '\n') {
							return searchSlice{}, false
						}
						out[i] = *h
					default:
						return searchSlice{}, false
					}
				}
				return searchSlice{kind: searchSliceGrep, grep: out}, true
			case searchSliceGrepMany:
				firstItem, ok := extractGrepManyMapItem(first)
				if !ok {
					return searchSlice{}, false
				}
				out := make([]grepManyResult, len(s))
				out[0] = firstItem
				for i := 1; i < len(s); i++ {
					switch r := s[i].(type) {
					case map[string]any:
						gm, ok := extractGrepManyMapItem(r)
						if !ok {
							return searchSlice{}, false
						}
						out[i] = gm
					case grepManyResult:
						for j := range r.Hits {
							if strings.ContainsRune(r.Hits[j].Text, '\n') {
								return searchSlice{}, false
							}
						}
						out[i] = r
					case *grepManyResult:
						if r == nil {
							return searchSlice{}, false
						}
						for j := range r.Hits {
							if strings.ContainsRune(r.Hits[j].Text, '\n') {
								return searchSlice{}, false
							}
						}
						out[i] = *r
					default:
						return searchSlice{}, false
					}
				}
				return searchSlice{kind: searchSliceGrepMany, grepMany: out}, true
			case searchSliceCallers:
				firstItem, ok := extractCallerMapItem(first)
				if !ok {
					return searchSlice{}, false
				}
				out := make([]callerEntry, len(s))
				out[0] = firstItem
				for i := 1; i < len(s); i++ {
					switch c := s[i].(type) {
					case map[string]any:
						ce, ok := extractCallerMapItem(c)
						if !ok {
							return searchSlice{}, false
						}
						out[i] = ce
					case *callerEntry:
						if c == nil || c.Text != "" {
							return searchSlice{}, false
						}
						out[i] = *c
					case callerEntry:
						if c.Text != "" {
							return searchSlice{}, false
						}
						out[i] = c
					default:
						return searchSlice{}, false
					}
				}
				return searchSlice{kind: searchSliceCallers, callers: out}, true
			case searchSliceFindSymbol:
				firstItem, ok := extractFindSymbolMapItem(first)
				if !ok {
					return searchSlice{}, false
				}
				out := make([]symHit, len(s))
				out[0] = firstItem
				for i := 1; i < len(s); i++ {
					switch h := s[i].(type) {
					case map[string]any:
						sh, ok := extractFindSymbolMapItem(h)
						if !ok {
							return searchSlice{}, false
						}
						out[i] = sh
					case symHit:
						if h.Text != "" {
							return searchSlice{}, false
						}
						out[i] = h
					case *symHit:
						if h == nil || h.Text != "" {
							return searchSlice{}, false
						}
						out[i] = *h
					default:
						return searchSlice{}, false
					}
				}
				return searchSlice{kind: searchSliceFindSymbol, findSymbol: out}, true
			case searchSliceZipEntries:
				firstItem, ok := extractZipEntryMapItem(first)
				if !ok {
					return searchSlice{}, false
				}
				out := make([]zipEntryInfo, len(s))
				out[0] = firstItem
				for i := 1; i < len(s); i++ {
					switch e := s[i].(type) {
					case map[string]any:
						ze, ok := extractZipEntryMapItem(e)
						if !ok {
							return searchSlice{}, false
						}
						out[i] = ze
					case zipEntryInfo:
						out[i] = e
					case *zipEntryInfo:
						if e == nil {
							return searchSlice{}, false
						}
						out[i] = *e
					default:
						return searchSlice{}, false
					}
				}
				return searchSlice{kind: searchSliceZipEntries, zipEntries: out}, true
			case searchSliceZipGrep:
				firstItem, ok := extractZipGrepMapItem(first)
				if !ok {
					return searchSlice{}, false
				}
				out := make([]grepHit, len(s))
				out[0] = firstItem
				for i := 1; i < len(s); i++ {
					switch h := s[i].(type) {
					case map[string]any:
						gh, ok := extractZipGrepMapItem(h)
						if !ok {
							return searchSlice{}, false
						}
						out[i] = gh
					case zipGrepHit:
						if hasPlainTextNewline(h.Entry) || hasPlainTextNewline(h.Text) {
							return searchSlice{}, false
						}
						out[i] = grepHit{File: h.Entry, Line: h.Line, Text: h.Text}
					case *zipGrepHit:
						if h == nil || hasPlainTextNewline(h.Entry) || hasPlainTextNewline(h.Text) {
							return searchSlice{}, false
						}
						out[i] = grepHit{File: h.Entry, Line: h.Line, Text: h.Text}
					default:
						return searchSlice{}, false
					}
				}
				return searchSlice{kind: searchSliceZipGrep, grep: out}, true
			case searchSliceEditFiles:
				firstItem, ok := extractEditFileMapItem(first)
				if !ok {
					return searchSlice{}, false
				}
				out := make([]editFileItem, len(s))
				out[0] = firstItem
				for i := 1; i < len(s); i++ {
					m, ok := s[i].(map[string]any)
					if !ok {
						return searchSlice{}, false
					}
					item, ok := extractEditFileMapItem(m)
					if !ok {
						return searchSlice{}, false
					}
					out[i] = item
				}
				return searchSlice{kind: searchSliceEditFiles, editFiles: out}, true
			case searchSliceEditResults:
				firstItem, ok := extractEditResultMapItem(first)
				if !ok {
					return searchSlice{}, false
				}
				out := make([]editResultItem, len(s))
				out[0] = firstItem
				for i := 1; i < len(s); i++ {
					m, ok := s[i].(map[string]any)
					if !ok {
						return searchSlice{}, false
					}
					item, ok := extractEditResultMapItem(m)
					if !ok {
						return searchSlice{}, false
					}
					out[i] = item
				}
				return searchSlice{kind: searchSliceEditResults, editResults: out}, true
			default:
				return searchSlice{}, false
			}
		default:
			return searchSlice{}, false
		}
	default:
		return searchSlice{}, false
	}
}

func writeSearchLineRange(b *strings.Builder, start, end int) bool {
	if (start > 0 && end > 0 && end != start) || start < 0 || end < 0 || (start == 0 && end > 0) {
		b.WriteByte('L')
		appendInt(b, int64(start))
		b.WriteByte('-')
		appendInt(b, int64(end))
		return true
	}
	if start > 0 {
		b.WriteByte('L')
		appendInt(b, int64(start))
		return true
	}
	return false
}

func writeSearchSymName(b *strings.Builder, receiver, name string) {
	if receiver != "" {
		if name == "" {
			b.WriteString(receiver)
			return
		}
		if !strings.HasPrefix(name, receiver+".") {
			b.WriteString(receiver)
			b.WriteByte('.')
		}
	}
	b.WriteString(name)
}

func writeSearchSymbolItem(b *strings.Builder, sym searchSymbolItem) {
	b.WriteString(sym.Kind)
	b.WriteByte(' ')
	writeSearchSymName(b, sym.Receiver, sym.Name)
	if sym.Line > 0 || sym.EndLine > 0 {
		b.WriteByte(' ')
		writeSearchLineRange(b, sym.Line, sym.EndLine)
	}
	if sym.Signature != "" {
		b.WriteString(": ")
		b.WriteString(sym.Signature)
	}
}

func writeGrepHitsGrouped(b *strings.Builder, hits []grepHit) {
	lastFile := ""
	hasLast := false
	for _, h := range hits {
		if !hasLast || h.File != lastFile {
			if hasLast {
				b.WriteByte('\n')
			}
			b.WriteString(h.File)
			b.WriteString(":\n")
			lastFile = h.File
			hasLast = true
		} else {
			b.WriteByte('\n')
		}
		appendInt(b, int64(h.Line))
		b.WriteString(": ")
		b.WriteString(h.Text)
	}
}

func writeGrepManyHitsGrouped(b *strings.Builder, hits []grepManyHit) {
	lastFile := ""
	hasLast := false
	for _, h := range hits {
		if !hasLast || h.File != lastFile {
			if hasLast {
				b.WriteByte('\n')
			}
			b.WriteString(h.File)
			b.WriteString(":\n")
			lastFile = h.File
			hasLast = true
		} else {
			b.WriteByte('\n')
		}
		appendInt(b, int64(h.Line))
		b.WriteString(": ")
		b.WriteString(h.Text)
	}
}

func writeGrepManyItem(b *strings.Builder, r grepManyResult) {
	b.WriteString("=== ")
	if r.Name != "" {
		b.WriteString(r.Name)
		b.WriteString(" (")
		b.WriteString(r.Pattern)
		b.WriteByte(')')
	} else {
		b.WriteString(r.Pattern)
	}
	b.WriteString(" (")
	appendInt(b, int64(r.Count))
	if r.Count == 1 {
		b.WriteString(" hit")
	} else {
		b.WriteString(" hits")
	}
	if r.Truncated {
		b.WriteString(", truncated")
	}
	if r.SkippedLargeFiles != 0 {
		b.WriteString(", skippedLargeFiles=")
		appendInt(b, int64(r.SkippedLargeFiles))
	}
	b.WriteString(") ===")
	if len(r.Hits) > 0 {
		b.WriteByte('\n')
		writeGrepManyHitsGrouped(b, r.Hits)
	}
}

func writeCallerItem(b *strings.Builder, c callerEntry, idx int) {
	b.WriteString(formatFileSymbolLabel(c.File, c.Receiver, c.Caller, idx))
	var rangeBuf strings.Builder
	if writeSearchLineRange(&rangeBuf, c.StartLine, c.EndLine) {
		b.WriteByte(' ')
		b.WriteString(rangeBuf.String())
	}
	if len(c.HitLines) > 0 {
		b.WriteString(" hits=")
		b.WriteString(formatCompactIntList(c.HitLines))
	}
	for _, sn := range c.Snippets {
		b.WriteString("\n  ")
		b.WriteString(sn)
	}
}

func writeFindSymbolItem(b *strings.Builder, h symHit) {
	b.WriteString(h.File)
	if h.Line > 0 || h.EndLine > 0 {
		b.WriteByte(':')
		writeSearchLineRange(b, h.Line, h.EndLine)
	}
	b.WriteByte(' ')
	b.WriteString(h.Kind)
	b.WriteByte(' ')
	writeSearchSymName(b, h.Receiver, h.Name)
	if h.Truncated {
		b.WriteString(" [truncated]")
	}
	if h.Signature != "" {
		b.WriteString(": ")
		b.WriteString(h.Signature)
	}
}

func writeZipEntryItem(b *strings.Builder, e zipEntryInfo) {
	b.WriteString(e.Name)
	if e.IsDir {
		b.WriteString(" [dir]")
		if e.Size == 0 && e.CompressedSize == 0 {
			return
		}
	}
	b.WriteByte(' ')
	appendUint(b, e.Size)
	b.WriteString("B (")
	appendUint(b, e.CompressedSize)
	b.WriteString("B compressed)")
}

func writeEditFileItem(b *strings.Builder, item editFileItem) {
	b.WriteString(item.File)
	b.WriteString(" (")
	appendInt(b, int64(item.Occurrences))
	b.WriteByte(')')
	if item.Error != "" {
		b.WriteString(": ")
		b.WriteString(item.Error)
	}
}

func writeEditResultItem(b *strings.Builder, item editResultItem) {
	b.WriteString(item.File)
	b.WriteString(" (")
	wrotePart := false
	writeSep := func() {
		if wrotePart {
			b.WriteString(", ")
		}
		wrotePart = true
	}
	if item.HasLineRange {
		writeSep()
		b.WriteString("lines ")
		appendInt(b, int64(item.StartLine))
		b.WriteByte('-')
		appendInt(b, int64(item.EndLine))
	} else if item.HasOccurrences {
		writeSep()
		appendInt(b, int64(item.Occurrences))
	}
	if item.HasEditsApplied {
		writeSep()
		b.WriteString("editsApplied=")
		appendInt(b, int64(item.EditsApplied))
	}
	if !item.Ok || item.Error != "" {
		writeSep()
		b.WriteString("error")
	} else if !item.Changed {
		writeSep()
		b.WriteString("unchanged")
	}
	if item.DryRun {
		writeSep()
		b.WriteString("dryRun")
	}
	b.WriteByte(')')
	if item.Error != "" {
		b.WriteString(": ")
		b.WriteString(item.Error)
	}
}

func renderSearchSliceFull(s searchSlice) string {
	var b strings.Builder
	switch s.kind {
	case searchSliceSymbols:
		b.Grow(len(s.symbols) * 48)
		for i, sym := range s.symbols {
			if i > 0 {
				b.WriteByte('\n')
			}
			writeSearchSymbolItem(&b, sym)
		}
	case searchSliceGrep, searchSliceZipGrep:
		b.Grow(len(s.grep) * 48)
		writeGrepHitsGrouped(&b, s.grep)
	case searchSliceGrepMany:
		b.Grow(len(s.grepMany) * 96)
		for i, r := range s.grepMany {
			if i > 0 {
				b.WriteByte('\n')
			}
			writeGrepManyItem(&b, r)
		}
	case searchSliceCallers:
		b.Grow(len(s.callers) * 96)
		for i, c := range s.callers {
			if i > 0 {
				b.WriteByte('\n')
			}
			writeCallerItem(&b, c, i)
		}
	case searchSliceFindSymbol:
		b.Grow(len(s.findSymbol) * 64)
		for i, h := range s.findSymbol {
			if i > 0 {
				b.WriteByte('\n')
			}
			writeFindSymbolItem(&b, h)
		}
	case searchSliceZipEntries:
		b.Grow(len(s.zipEntries) * 48)
		for i, e := range s.zipEntries {
			if i > 0 {
				b.WriteByte('\n')
			}
			writeZipEntryItem(&b, e)
		}
	case searchSliceEditFiles:
		b.Grow(len(s.editFiles) * 32)
		for i, e := range s.editFiles {
			if i > 0 {
				b.WriteByte('\n')
			}
			writeEditFileItem(&b, e)
		}
	case searchSliceEditResults:
		b.Grow(len(s.editResults) * 36)
		for i, e := range s.editResults {
			if i > 0 {
				b.WriteByte('\n')
			}
			writeEditResultItem(&b, e)
		}
	}
	return b.String()
}

func compactGrepSliceForBudget(hits []grepHit, budget int) (string, int, bool) {
	n := len(hits)
	if n == 0 || budget < 32 {
		return "", 0, false
	}
	if n == 1 {
		var b strings.Builder
		writeGrepHitsGrouped(&b, hits)
		out := b.String()
		if len(out) <= budget {
			return out, 1, true
		}
		trimmed := trimPlainMultilineString(out, budget)
		if len(trimmed) <= budget {
			return trimmed, 1, true
		}
		return "", 0, false
	}

	markerWorstLen := len("\n... (+ more items)\n") + decimalLen(n)
	if budget <= markerWorstLen+16 {
		return "", 0, false
	}
	avail := budget - markerWorstLen
	headBudget := avail
	if avail >= 160 && n >= 4 {
		headBudget = (avail * 7) / 10
	}

	headCount := 0
	headUsed := 0
	lastHeadFile := ""
	for i := range n {
		h := hits[i]
		lineLen := decimalLen(h.Line) + 2 + len(h.Text)
		cost := 0
		if headCount == 0 {
			cost = len(h.File) + 2 + lineLen
		} else if h.File != lastHeadFile {
			cost = 1 + len(h.File) + 2 + lineLen
		} else {
			cost = 1 + lineLen
		}
		if headUsed+cost > headBudget {
			break
		}
		headUsed += cost
		headCount++
		lastHeadFile = h.File
	}

	tailBudget := avail - headUsed
	tailCount := 0
	tailUsed := 0
	nextTailFile := ""
	for i := n - 1; i >= headCount; i-- {
		h := hits[i]
		lineLen := decimalLen(h.Line) + 2 + len(h.Text)
		cost := 0
		if tailCount == 0 {
			cost = len(h.File) + 2 + lineLen
		} else if h.File == nextTailFile {
			cost = 1 + lineLen
		} else {
			cost = len(h.File) + 2 + lineLen + 1
		}
		if tailUsed+cost > tailBudget {
			break
		}
		tailUsed += cost
		tailCount++
		nextTailFile = h.File
	}

	if headCount == 0 && tailCount == 0 {
		return "", 0, false
	}
	omitted := n - headCount - tailCount
	if omitted <= 0 {
		var b strings.Builder
		writeGrepHitsGrouped(&b, hits)
		out := b.String()
		if len(out) <= budget {
			return out, n, true
		}
		return "", 0, false
	}

	var b strings.Builder
	b.Grow(min(budget, headUsed+tailUsed+markerWorstLen))
	if headCount > 0 {
		writeGrepHitsGrouped(&b, hits[:headCount])
		b.WriteByte('\n')
	}
	b.WriteString("... (+")
	appendInt(&b, int64(omitted))
	b.WriteString(" more items)")
	if tailCount > 0 {
		b.WriteByte('\n')
		writeGrepHitsGrouped(&b, hits[n-tailCount:])
	}
	out := b.String()
	if len(out) > budget {
		return "", 0, false
	}
	return out, headCount + tailCount, true
}

func compactPlainBlocksForBudget(n, budget int, renderItem func(int) string) (string, int, bool, bool) {
	if n == 0 || budget < 32 {
		return "", 0, false, false
	}
	if n == 1 {
		item0 := renderItem(0)
		if len(item0) <= budget {
			return item0, 1, false, true
		}
		trimmed := trimPlainMultilineString(item0, budget)
		if len(trimmed) <= budget {
			return trimmed, 1, true, true
		}
		return "", 0, false, false
	}

	markerWorstLen := len("\n... (+ more items)\n") + decimalLen(n)
	if budget <= markerWorstLen+16 {
		return "", 0, false, false
	}
	avail := budget - markerWorstLen
	headBudget := avail
	if avail >= 160 && n >= 4 {
		headBudget = (avail * 7) / 10
	}

	headParts := make([]string, 0, min(n, 32))
	headUsed := 0
	headTruncated := false
	for i := range n {
		item := renderItem(i)
		sep := 0
		if len(headParts) > 0 {
			sep = 1
		}
		if headUsed+sep+len(item) <= headBudget {
			headParts = append(headParts, item)
			headUsed += sep + len(item)
			continue
		}
		if len(headParts) == 0 {
			trimmed := trimPlainMultilineString(item, headBudget)
			if len(trimmed) > 0 && len(trimmed) <= headBudget {
				headParts = append(headParts, trimmed)
				headUsed = len(trimmed)
				headTruncated = len(trimmed) < len(item)
			}
		}
		break
	}
	headCount := len(headParts)

	tailBudget := avail - headUsed
	tailPartsRev := make([]string, 0, min(n-headCount, 16))
	tailUsed := 0
	for i := n - 1; i >= headCount; i-- {
		item := renderItem(i)
		sep := 0
		if len(tailPartsRev) > 0 {
			sep = 1
		}
		if tailUsed+sep+len(item) > tailBudget {
			break
		}
		tailPartsRev = append(tailPartsRev, item)
		tailUsed += sep + len(item)
	}
	tailCount := len(tailPartsRev)

	if headCount == 0 && tailCount == 0 {
		return "", 0, false, false
	}
	omitted := n - headCount - tailCount
	if omitted <= 0 {
		var b strings.Builder
		b.Grow(headUsed + tailUsed + 1)
		for i, p := range headParts {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(p)
		}
		for i := tailCount - 1; i >= 0; i-- {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(tailPartsRev[i])
		}
		out := b.String()
		if len(out) <= budget {
			return out, n, headTruncated, true
		}
		return "", 0, false, false
	}

	var b strings.Builder
	b.Grow(min(budget, headUsed+tailUsed+markerWorstLen))
	for i, p := range headParts {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(p)
	}
	if headCount > 0 {
		b.WriteByte('\n')
	}
	b.WriteString("... (+")
	appendInt(&b, int64(omitted))
	b.WriteString(" more items)")
	for i := tailCount - 1; i >= 0; i-- {
		b.WriteByte('\n')
		b.WriteString(tailPartsRev[i])
	}
	out := b.String()
	if len(out) > budget {
		return "", 0, false, false
	}
	return out, headCount + tailCount, headTruncated, true
}

func compactSearchSliceForBudget(s searchSlice, budget int) (string, int, bool, bool) {
	switch s.kind {
	case searchSliceGrep, searchSliceZipGrep:
		out, shown, ok := compactGrepSliceForBudget(s.grep, budget)
		return out, shown, false, ok
	case searchSliceSymbols:
		return compactPlainBlocksForBudget(len(s.symbols), budget, func(i int) string {
			var b strings.Builder
			writeSearchSymbolItem(&b, s.symbols[i])
			return b.String()
		})
	case searchSliceGrepMany:
		return compactPlainBlocksForBudget(len(s.grepMany), budget, func(i int) string {
			var b strings.Builder
			writeGrepManyItem(&b, s.grepMany[i])
			return b.String()
		})
	case searchSliceCallers:
		return compactPlainBlocksForBudget(len(s.callers), budget, func(i int) string {
			var b strings.Builder
			writeCallerItem(&b, s.callers[i], i)
			return b.String()
		})
	case searchSliceFindSymbol:
		return compactPlainBlocksForBudget(len(s.findSymbol), budget, func(i int) string {
			var b strings.Builder
			writeFindSymbolItem(&b, s.findSymbol[i])
			return b.String()
		})
	case searchSliceZipEntries:
		return compactPlainBlocksForBudget(len(s.zipEntries), budget, func(i int) string {
			var b strings.Builder
			writeZipEntryItem(&b, s.zipEntries[i])
			return b.String()
		})
	case searchSliceEditFiles:
		return compactPlainBlocksForBudget(len(s.editFiles), budget, func(i int) string {
			var b strings.Builder
			writeEditFileItem(&b, s.editFiles[i])
			return b.String()
		})
	case searchSliceEditResults:
		return compactPlainBlocksForBudget(len(s.editResults), budget, func(i int) string {
			var b strings.Builder
			writeEditResultItem(&b, s.editResults[i])
			return b.String()
		})
	default:
		return "", 0, false, false
	}
}

const (
	tabularSliceMinRows = 3
	tabularSliceMinCols = 2
	tabularSliceMaxCols = 16
)

type tabularSlice struct {
	header     string
	rows       []string
	totalBytes int
}

func hasTSVUnsafeChar(s string) bool {
	return strings.ContainsAny(s, "\r\n\t")
}

func appendTabularFloat(b *strings.Builder, f float64, bits int) bool {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return false
	}
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs != 0 {
		if bits == 64 && (abs < 1e-6 || abs >= 1e21) || bits == 32 && (float32(abs) < 1e-6 || float32(abs) >= 1e21) {
			fmtByte = 'e'
		}
	}
	var buf [64]byte
	out := strconv.AppendFloat(buf[:0], f, fmtByte, -1, bits)
	if fmtByte == 'e' {
		n := len(out)
		if n >= 4 && out[n-4] == 'e' && out[n-3] == '-' && out[n-2] == '0' {
			out[n-2] = out[n-1]
			out = out[:n-1]
		}
	}
	b.Write(out)
	return true
}

const tabularMaxArrayCellItems = 64

func hasTSVArrayElemUnsafeChar(s string) bool {
	return strings.ContainsAny(s, "\r\n\t,[]")
}

func appendTabularScalarAtom(b *strings.Builder, v any, inArray bool) bool {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
		return true
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
		return true
	case string:
		if inArray {
			if hasTSVArrayElemUnsafeChar(x) {
				return false
			}
		} else if hasTSVUnsafeChar(x) {
			return false
		}
		b.WriteString(x)
		return true
	case int:
		appendInt(b, int64(x))
		return true
	case int64:
		appendInt(b, x)
		return true
	case int32:
		appendInt(b, int64(x))
		return true
	case int16:
		appendInt(b, int64(x))
		return true
	case int8:
		appendInt(b, int64(x))
		return true
	case uint:
		var buf [24]byte
		b.Write(strconv.AppendUint(buf[:0], uint64(x), 10))
		return true
	case uint64:
		var buf [24]byte
		b.Write(strconv.AppendUint(buf[:0], x, 10))
		return true
	case uint32:
		var buf [24]byte
		b.Write(strconv.AppendUint(buf[:0], uint64(x), 10))
		return true
	case uint16:
		var buf [24]byte
		b.Write(strconv.AppendUint(buf[:0], uint64(x), 10))
		return true
	case uint8:
		var buf [24]byte
		b.Write(strconv.AppendUint(buf[:0], uint64(x), 10))
		return true
	case uintptr:
		var buf [24]byte
		b.Write(strconv.AppendUint(buf[:0], uint64(x), 10))
		return true
	case float64:
		return appendTabularFloat(b, x, 64)
	case float32:
		return appendTabularFloat(b, float64(x), 32)
	default:
		return false
	}
}

func appendTabularCell(b *strings.Builder, v any) bool {
	if appendTabularScalarAtom(b, v, false) {
		return true
	}
	switch x := v.(type) {
	case []string:
		if len(x) > tabularMaxArrayCellItems {
			return false
		}
		b.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if hasTSVArrayElemUnsafeChar(item) {
				return false
			}
			b.WriteString(item)
		}
		b.WriteByte(']')
		return true
	case []int:
		if len(x) > tabularMaxArrayCellItems {
			return false
		}
		b.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			appendInt(b, int64(item))
		}
		b.WriteByte(']')
		return true
	case []int64:
		if len(x) > tabularMaxArrayCellItems {
			return false
		}
		b.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			appendInt(b, item)
		}
		b.WriteByte(']')
		return true
	case []float64:
		if len(x) > tabularMaxArrayCellItems {
			return false
		}
		b.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if !appendTabularFloat(b, item, 64) {
				return false
			}
		}
		b.WriteByte(']')
		return true
	case []bool:
		if len(x) > tabularMaxArrayCellItems {
			return false
		}
		b.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if item {
				b.WriteString("true")
			} else {
				b.WriteString("false")
			}
		}
		b.WriteByte(']')
		return true
	case []any:
		if len(x) > tabularMaxArrayCellItems {
			return false
		}
		b.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if !appendTabularScalarAtom(b, item, true) {
				return false
			}
		}
		b.WriteByte(']')
		return true
	default:
		return false
	}
}

func extractTabularSliceFromMaps(orig any, n int, rowAt func(int) (map[string]any, bool)) (tabularSlice, bool) {
	if n < tabularSliceMinRows {
		return tabularSlice{}, false
	}
	keyCounts := make(map[string]int, tabularSliceMaxCols)
	var hasEmptyStr map[string]bool
	totalPopulated := 0
	for i := range n {
		row, ok := rowAt(i)
		if !ok || len(row) == 0 {
			return tabularSlice{}, false
		}
		totalPopulated += len(row)
		for k, val := range row {
			if _, seen := keyCounts[k]; !seen {
				if len(keyCounts) >= tabularSliceMaxCols || hasTSVUnsafeChar(k) {
					return tabularSlice{}, false
				}
			}
			keyCounts[k]++
			if s, isStr := val.(string); isStr && s == "" {
				if hasEmptyStr == nil {
					hasEmptyStr = make(map[string]bool)
				}
				hasEmptyStr[k] = true
			}
		}
	}
	numCols := len(keyCounts)
	if numCols < tabularSliceMinCols || numCols > tabularSliceMaxCols {
		return tabularSlice{}, false
	}
	if totalPopulated*2 < n*numCols {
		return tabularSlice{}, false
	}
	maxKeyCount := 0
	keys := make([]string, 0, numCols)
	headerLen := numCols - 1
	for k, cnt := range keyCounts {
		if cnt > maxKeyCount {
			maxKeyCount = cnt
		}
		// Reject sparse columns that mix omitted keys with explicit empty strings
		// so empty cells never become ambiguous.
		if cnt < n && hasEmptyStr[k] {
			return tabularSlice{}, false
		}
		keys = append(keys, k)
		headerLen += len(k)
	}
	if maxKeyCount*2 <= n {
		return tabularSlice{}, false
	}
	slices.Sort(keys)

	var hb strings.Builder
	hb.Grow(headerLen)
	for i, k := range keys {
		if i > 0 {
			hb.WriteByte('\t')
		}
		hb.WriteString(k)
	}
	header := hb.String()

	keyJSONLens := make([]int, numCols)
	for j, k := range keys {
		kl, ok := tabularStringJSONLen(k)
		if !ok {
			keyJSONLens = nil
			break
		}
		keyJSONLens[j] = kl + 1 // "<k>":
	}
	exactJSON := keyJSONLens != nil
	jsonLen := 2 + (n - 1) // outer [] and row commas

	endOffsets := make([]int, n)
	totalBytes := len(header)
	var rb strings.Builder
	rb.Grow(n * (headerLen + 16))
	for i := range n {
		row, ok := rowAt(i)
		if !ok || len(row) == 0 {
			return tabularSlice{}, false
		}
		rowStart := rb.Len()
		rowJSONLen := 2 // {}
		rowPopulated := 0
		for j, k := range keys {
			if j > 0 {
				rb.WriteByte('\t')
			}
			val, exists := row[k]
			if !exists {
				continue
			}
			if !appendTabularCell(&rb, val) {
				return tabularSlice{}, false
			}
			if exactJSON {
				vl, vok := tabularScalarJSONLen(val)
				if !vok {
					exactJSON = false
				} else {
					if rowPopulated > 0 {
						rowJSONLen++ // ','
					}
					rowJSONLen += keyJSONLens[j] + vl
					rowPopulated++
				}
			}
		}
		if exactJSON {
			jsonLen += rowJSONLen
		}
		endOffsets[i] = rb.Len()
		rowLen := endOffsets[i] - rowStart
		totalBytes += 1 + rowLen
		if i == 0 && n > 1 {
			if want := n * rowLen; want > rb.Cap() {
				rb.Grow(want - rb.Len())
			}
		}
	}

	// Verify TSV output is strictly shorter in bytes than compact JSON.
	if exactJSON {
		if jsonLen <= totalBytes {
			return tabularSlice{}, false
		}
	} else if _, fitsInTSVLen := marshalCompactNoEscapeBounded(orig, totalBytes); fitsInTSVLen {
		return tabularSlice{}, false
	}

	allRows := rb.String()
	rows := make([]string, n)
	prev := 0
	for i, end := range endOffsets {
		rows[i] = allRows[prev:end]
		prev = end
	}

	return tabularSlice{
		header:     header,
		rows:       rows,
		totalBytes: totalBytes,
	}, true
}

func tabularStringJSONLen(s string) (int, bool) {
	n := 2 + len(s)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == '"' || c == '\\' || c >= 0x80 {
			return 0, false
		}
	}
	return n, true
}

func tabularScalarJSONLen(val any) (int, bool) {
	switch v := val.(type) {
	case nil:
		return 4, true
	case bool:
		if v {
			return 4, true
		}
		return 5, true
	case string:
		return tabularStringJSONLen(v)
	case int:
		return decimalLen(v), true
	case int64:
		var buf [24]byte
		return len(strconv.AppendInt(buf[:0], v, 10)), true
	case int32:
		return decimalLen(int(v)), true
	case uint:
		var buf [24]byte
		return len(strconv.AppendUint(buf[:0], uint64(v), 10)), true
	case uint64:
		var buf [24]byte
		return len(strconv.AppendUint(buf[:0], v, 10)), true
	case uint32:
		var buf [24]byte
		return len(strconv.AppendUint(buf[:0], uint64(v), 10)), true
	case []string:
		total := 2
		for i, item := range v {
			if i > 0 {
				total++
			}
			l, ok := tabularStringJSONLen(item)
			if !ok {
				return 0, false
			}
			total += l
		}
		return total, true
	case []int:
		total := 2
		for i, item := range v {
			if i > 0 {
				total++
			}
			total += decimalLen(item)
		}
		return total, true
	case []int64:
		total := 2
		var buf [24]byte
		for i, item := range v {
			if i > 0 {
				total++
			}
			total += len(strconv.AppendInt(buf[:0], item, 10))
		}
		return total, true
	case []bool:
		total := 2
		for i, item := range v {
			if i > 0 {
				total++
			}
			if item {
				total += 4
			} else {
				total += 5
			}
		}
		return total, true
	case []any:
		total := 2
		for i, item := range v {
			if i > 0 {
				total++
			}
			switch item.(type) {
			case []any, []string, []int, []int64, []float64, []bool:
				return 0, false
			}
			l, ok := tabularScalarJSONLen(item)
			if !ok {
				return 0, false
			}
			total += l
		}
		return total, true
	default:
		return 0, false
	}
}

func extractTabularSlice(v any) (tabularSlice, bool) {
	switch s := v.(type) {
	case []map[string]any:
		return extractTabularSliceFromMaps(v, len(s), func(i int) (map[string]any, bool) {
			return s[i], s[i] != nil
		})
	case []any:
		return extractTabularSliceFromMaps(v, len(s), func(i int) (map[string]any, bool) {
			m, ok := s[i].(map[string]any)
			return m, ok && m != nil
		})
	default:
		return tabularSlice{}, false
	}
}

func renderTabularSliceFull(ts tabularSlice) string {
	var b strings.Builder
	b.Grow(ts.totalBytes)
	b.WriteString(ts.header)
	for _, row := range ts.rows {
		b.WriteByte('\n')
		b.WriteString(row)
	}
	return b.String()
}

func compactTabularSliceForBudget(ts tabularSlice, budget int) (string, int, bool, bool) {
	if len(ts.rows) == 0 {
		return "", 0, false, false
	}
	headerBytes := len(ts.header) + 1 // header + '\n'
	rowBudget := budget - headerBytes
	if rowBudget < 32 {
		return "", 0, false, false
	}
	body, shown, truncated, ok := compactPlainBlocksForBudget(len(ts.rows), rowBudget, func(i int) string {
		return ts.rows[i]
	})
	if !ok {
		return "", 0, false, false
	}
	var b strings.Builder
	b.Grow(headerBytes + len(body))
	b.WriteString(ts.header)
	b.WriteByte('\n')
	b.WriteString(body)
	return b.String(), shown, truncated, true
}

type stringSliceKind uint8

const (
	stringSliceNone stringSliceKind = iota
	stringSliceMultiline
	stringSliceGroupedPaths
	stringSliceLines
)

type groupedPathEntry struct {
	dir  string // includes trailing '/' when grouped, or "" for root-level entries
	base string
}

type stringSliceView struct {
	kind        stringSliceKind
	items       []string
	grouped     []groupedPathEntry
	renderedLen int
	rawBytes    int
}

const stringSliceMinBytes = 120

func hasSingleLineControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f {
			return true
		}
	}
	return false
}

func splitPathDirBase(p string) (dir, base string) {
	if p == "" {
		return "", ""
	}
	searchEnd := len(p)
	if p[searchEnd-1] == '/' {
		searchEnd--
	}
	idx := strings.LastIndexByte(p[:searchEnd], '/')
	if idx < 0 {
		return "", p
	}
	return p[:idx+1], p[idx+1:]
}

func isNonPathSlashString(s string) bool {
	if strings.Contains(s, "://") || strings.Contains(s, " / ") {
		return true
	}
	// Reject purely numeric slash-separated values such as dates ("2026/01/01", "01/15/2026").
	hasDigit := false
	allDigitsOrSlash := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
		} else if c != '/' {
			allDigitsOrSlash = false
			break
		}
	}
	return hasDigit && allDigitsOrSlash
}

func groupPathsByDir(items []string) []groupedPathEntry {
	out := make([]groupedPathEntry, len(items))
	for i, p := range items {
		dir, base := splitPathDirBase(p)
		out[i] = groupedPathEntry{dir: dir, base: base}
	}
	return out
}

func groupedPathsRenderedLen(entries []groupedPathEntry) int {
	total := 0
	lastDir := ""
	hasLast := false
	for _, e := range entries {
		if e.dir == "" {
			if hasLast {
				total++
			}
			total += len(e.base)
			lastDir = ""
			hasLast = true
			continue
		}
		if !hasLast || e.dir != lastDir {
			if hasLast {
				total++
			}
			total += len(e.dir) + 4 + len(e.base) // dir + ":\n  " + base
			lastDir = e.dir
			hasLast = true
		} else {
			total += 3 + len(e.base) // "\n  " + base
		}
	}
	return total
}

func writeGroupedPathEntries(b *strings.Builder, entries []groupedPathEntry) {
	lastDir := ""
	hasLast := false
	for _, e := range entries {
		if e.dir == "" {
			if hasLast {
				b.WriteByte('\n')
			}
			b.WriteString(e.base)
			lastDir = ""
			hasLast = true
			continue
		}
		if !hasLast || e.dir != lastDir {
			if hasLast {
				b.WriteByte('\n')
			}
			b.WriteString(e.dir)
			b.WriteString(":\n  ")
			b.WriteString(e.base)
			lastDir = e.dir
			hasLast = true
		} else {
			b.WriteString("\n  ")
			b.WriteString(e.base)
		}
	}
}

func multilineStringSliceRenderedLen(items []string) int {
	if len(items) == 0 {
		return 0
	}
	total := len(items) - 1
	for i, s := range items {
		total += 10 + decimalLen(i) // "=== [" + i + "] ==="
		if trimmed := strings.TrimRight(s, "\n"); trimmed != "" {
			total += 1 + len(trimmed)
		}
	}
	return total
}

// extractStringSliceView inspects []string and homogeneous string []any slices and
// classifies them as multiline plain-text blocks, directory-grouped path lists,
// or newline-delimited lines when >= 120 bytes without ambiguous control chars.
func extractStringSliceView(v any) (stringSliceView, bool) {
	if v == nil {
		return stringSliceView{}, false
	}
	var items []string
	switch s := v.(type) {
	case []string:
		if len(s) == 0 {
			return stringSliceView{}, false
		}
		items = s
	case []any:
		if len(s) == 0 {
			return stringSliceView{}, false
		}
		if _, ok := s[0].(string); !ok {
			return stringSliceView{}, false
		}
		items = make([]string, len(s))
		for i, elem := range s {
			str, ok := elem.(string)
			if !ok {
				return stringSliceView{}, false
			}
			items[i] = str
		}
	default:
		return stringSliceView{}, false
	}

	totalBytes := 0
	mlBytes := 0
	hasNewline := false
	hasControl := false
	hasSlash := false
	hasNonPathSlash := false
	for _, s := range items {
		totalBytes += len(s)
		if strings.IndexByte(s, '\n') >= 0 {
			hasNewline = true
			mlBytes += len(s)
			continue
		}
		if !hasControl && hasSingleLineControlChar(s) {
			hasControl = true
		}
		if strings.IndexByte(s, '/') >= 0 {
			hasSlash = true
			if !hasNonPathSlash && isNonPathSlashString(s) {
				hasNonPathSlash = true
			}
		}
	}

	if hasNewline {
		if mlBytes < stringSliceMinBytes {
			return stringSliceView{}, false
		}
		return stringSliceView{
			kind:        stringSliceMultiline,
			items:       items,
			renderedLen: multilineStringSliceRenderedLen(items),
		}, true
	}
	if hasControl || totalBytes < stringSliceMinBytes {
		return stringSliceView{}, false
	}
	flatLen := totalBytes + len(items) - 1
	if hasSlash && !hasNonPathSlash {
		grouped := groupPathsByDir(items)
		groupedLen := groupedPathsRenderedLen(grouped)
		if groupedLen < flatLen {
			return stringSliceView{
				kind:        stringSliceGroupedPaths,
				items:       items,
				grouped:     grouped,
				renderedLen: groupedLen,
				rawBytes:    totalBytes,
			}, true
		}
	}
	return stringSliceView{
		kind:        stringSliceLines,
		items:       items,
		renderedLen: flatLen,
	}, true
}

func renderStringSliceFull(sv stringSliceView) string {
	switch sv.kind {
	case stringSliceMultiline:
		var b strings.Builder
		b.Grow(sv.renderedLen)
		for i, s := range sv.items {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString("=== [")
			appendInt(&b, int64(i))
			b.WriteString("] ===")
			if trimmed := strings.TrimRight(s, "\n"); trimmed != "" {
				b.WriteByte('\n')
				b.WriteString(trimmed)
			}
		}
		return b.String()
	case stringSliceGroupedPaths:
		var b strings.Builder
		b.Grow(sv.renderedLen)
		writeGroupedPathEntries(&b, sv.grouped)
		return b.String()
	case stringSliceLines:
		return strings.Join(sv.items, "\n")
	default:
		return ""
	}
}

func compactGroupedPathsForBudget(entries []groupedPathEntry, budget int) (string, int, bool, bool) {
	n := len(entries)
	if n == 0 || budget < 32 {
		return "", 0, false, false
	}
	if n == 1 {
		var b strings.Builder
		writeGroupedPathEntries(&b, entries)
		out := b.String()
		if len(out) <= budget {
			return out, 1, false, true
		}
		trimmed := trimPlainMultilineString(out, budget)
		if len(trimmed) <= budget {
			return trimmed, 1, true, true
		}
		return "", 0, false, false
	}

	markerWorstLen := len("\n... (+ more items)\n") + decimalLen(n)
	if budget <= markerWorstLen+16 {
		return "", 0, false, false
	}
	avail := budget - markerWorstLen
	headBudget := avail
	if avail >= 160 && n >= 4 {
		headBudget = (avail * 7) / 10
	}

	headCount := 0
	headUsed := 0
	lastHeadDir := ""
	for i := range n {
		e := entries[i]
		cost := 0
		if e.dir == "" {
			cost = len(e.base)
			if headCount > 0 {
				cost++
			}
		} else if headCount == 0 {
			cost = len(e.dir) + 4 + len(e.base)
		} else if e.dir != lastHeadDir {
			cost = 1 + len(e.dir) + 4 + len(e.base)
		} else {
			cost = 3 + len(e.base)
		}
		if headUsed+cost > headBudget {
			break
		}
		headUsed += cost
		headCount++
		lastHeadDir = e.dir
	}

	tailBudget := avail - headUsed
	tailCount := 0
	tailUsed := 0
	nextTailDir := ""
	for i := n - 1; i >= headCount; i-- {
		e := entries[i]
		cost := 0
		if e.dir == "" {
			cost = len(e.base)
			if tailCount > 0 {
				cost++
			}
		} else if tailCount == 0 {
			cost = len(e.dir) + 4 + len(e.base)
		} else if e.dir == nextTailDir {
			cost = 3 + len(e.base)
		} else {
			cost = len(e.dir) + 4 + len(e.base) + 1
		}
		if tailUsed+cost > tailBudget {
			break
		}
		tailUsed += cost
		tailCount++
		nextTailDir = e.dir
	}

	if headCount == 0 && tailCount == 0 {
		return "", 0, false, false
	}
	omitted := n - headCount - tailCount
	if omitted <= 0 {
		var b strings.Builder
		writeGroupedPathEntries(&b, entries)
		out := b.String()
		if len(out) <= budget {
			return out, n, false, true
		}
		return "", 0, false, false
	}

	var b strings.Builder
	b.Grow(min(budget, headUsed+tailUsed+markerWorstLen))
	if headCount > 0 {
		writeGroupedPathEntries(&b, entries[:headCount])
		b.WriteByte('\n')
	}
	b.WriteString("... (+")
	appendInt(&b, int64(omitted))
	b.WriteString(" more items)")
	if tailCount > 0 {
		b.WriteByte('\n')
		writeGroupedPathEntries(&b, entries[n-tailCount:])
	}
	out := b.String()
	if len(out) > budget {
		return "", 0, false, false
	}
	return out, headCount + tailCount, false, true
}

func compactStringSliceForBudget(sv stringSliceView, budget int) (string, int, bool, bool) {
	switch sv.kind {
	case stringSliceGroupedPaths:
		return compactGroupedPathsForBudget(sv.grouped, budget)
	case stringSliceLines:
		return compactPlainBlocksForBudget(len(sv.items), budget, func(i int) string {
			return sv.items[i]
		})
	case stringSliceMultiline:
		items := make([]multilineSliceItem, len(sv.items))
		for i, s := range sv.items {
			items[i] = multilineSliceItem{
				header:      fmt.Sprintf("=== [%d] ===", i),
				text:        s,
				isMultiline: strings.IndexByte(s, '\n') >= 0,
			}
		}
		out, shown, ok := compactMultilineSliceForBudget(items, budget)
		return out, shown, false, ok
	default:
		return "", 0, false, false
	}
}
