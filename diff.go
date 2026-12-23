package main

import (
	"bytes"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
)

type diffOpKind uint8

const (
	opEqual diffOpKind = iota
	opDelete
	opInsert
)

type diffOp struct {
	kind diffOpKind
	line string
}

type myersResult struct {
	ops     []diffOp
	added   int
	removed int
	hasOps  bool
}

const (
	myersHardCapD         = 1500
	myersEarlyAbortProbeD = 25
	// Cap pooled slice capacities to bound idle pool memory.
	// 4096 int32s = 16 KiB (covers maxD=1500 -> 3001 entries including allocator rounding).
	myersMaxPooledVCap = 4096
	// 65536 int32s = 256 KiB (covers up to D≈361 without reallocation).
	myersMaxPooledTraceCap = 65536
	// 4096 string headers = 64 KiB; 4096 hash-table slots = 64 KiB (covers <=2048 lines at <=50% load).
	myersMaxPooledLinesCap = 4096
	myersMaxPooledHashCap  = 4096
)

type myersInt32Buf struct {
	s []int32
}

type diffLinesBuf struct {
	s []string
}

type myersHashTableBuf struct {
	keys   []uint64
	counts []int
}

var (
	// myersVPool holds zeroed int32 slices for Myers' frontier array v.
	// Callers must clear all modified entries before returning a buffer.
	myersVPool = sync.Pool{
		New: func() any { return &myersInt32Buf{} },
	}
	myersTracePool = sync.Pool{
		New: func() any { return &myersInt32Buf{} },
	}
	// diffLinesPool holds cleared []string buffers for line splitting.
	// Callers must release buffers via putDiffLinesBuf so string headers never pin backing arrays.
	diffLinesPool = sync.Pool{
		New: func() any { return &diffLinesBuf{} },
	}
	// myersHashTablePool holds zeroed open-addressed hash table buffers for hasEnoughCommonLines.
	// Callers must clear used slots before returning a buffer.
	myersHashTablePool = sync.Pool{
		New: func() any { return &myersHashTableBuf{} },
	}
)

// splitLinesPooled splits s on '\n' into a pooled []string slice with exact
// strings.Split(s, "\n") semantics. Callers must release the returned buffer
// via putDiffLinesBuf once the line slice is no longer referenced.
func splitLinesPooled(s string) (*diffLinesBuf, []string) {
	buf := diffLinesPool.Get().(*diffLinesBuf)
	n := strings.Count(s, "\n") + 1
	if cap(buf.s) < n {
		buf.s = make([]string, n)
	}
	lines := buf.s[:n]
	i := 0
	for {
		idx := strings.IndexByte(s, '\n')
		if idx < 0 {
			lines[i] = s
			break
		}
		lines[i] = s[:idx]
		s = s[idx+1:]
		i++
	}
	buf.s = lines
	return buf, lines
}

// putDiffLinesBuf clears all string references in buf and returns it to
// diffLinesPool when its capacity is within myersMaxPooledLinesCap.
func putDiffLinesBuf(buf *diffLinesBuf) {
	if buf == nil {
		return
	}
	clear(buf.s)
	if cap(buf.s) <= myersMaxPooledLinesCap {
		buf.s = buf.s[:0]
		diffLinesPool.Put(buf)
	}
}

// fnv1a64Line computes a non-zero 64-bit FNV-1a hash of a single line.
// Mapping 0 -> 1 reserves 0 as the empty-slot sentinel in the open-addressed table.
func fnv1a64Line(s string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	if h == 0 {
		return 1
	}
	return h
}

// hasEnoughCommonLines reports whether the hashed multiset intersection size of
// a and b is at least minCommon. Since LCS(a, b) <= multiset(a, b) <= multiset(hash(a), hash(b)),
// returning false proves that the minimum edit distance n + m - 2*LCS exceeds maxD,
// guaranteeing zero false early aborts.
func hasEnoughCommonLines(a, b []string, minCommon int) bool {
	if minCommon <= 0 {
		return true
	}
	small, large := a, b
	if len(small) > len(large) {
		small, large = b, a
	}
	if len(small) < minCommon {
		return false
	}

	capSize := 16
	need := len(small) * 2
	for capSize < need {
		capSize <<= 1
	}

	buf := myersHashTablePool.Get().(*myersHashTableBuf)
	if cap(buf.keys) < capSize || cap(buf.counts) < capSize {
		buf.keys = make([]uint64, capSize)
		buf.counts = make([]int, capSize)
	}
	keys := buf.keys[:capSize]
	counts := buf.counts[:capSize]
	defer func() {
		clear(keys)
		clear(counts)
		if cap(buf.keys) <= myersMaxPooledHashCap {
			myersHashTablePool.Put(buf)
		}
	}()

	mask := uint64(capSize - 1)
	for _, line := range small {
		h := fnv1a64Line(line)
		slot := h & mask
		for {
			k := keys[slot]
			if k == 0 {
				keys[slot] = h
				counts[slot] = 1
				break
			}
			if k == h {
				counts[slot]++
				break
			}
			slot = (slot + 1) & mask
		}
	}

	common := 0
	for i, line := range large {
		h := fnv1a64Line(line)
		slot := h & mask
		for {
			k := keys[slot]
			if k == 0 {
				break
			}
			if k == h {
				if counts[slot] > 0 {
					counts[slot]--
					common++
					if common >= minCommon {
						return true
					}
				}
				break
			}
			slot = (slot + 1) & mask
		}
		if common+(len(large)-1-i) < minCommon {
			return false
		}
	}
	return common >= minCommon
}

// myersLineDiff computes a minimal line-level edit script using Myers O(ND) algorithm.
// Falls back to simple prefix/suffix diff if edit distance exceeds myersHardCapD.
func myersLineDiff(a, b []string) []diffOp {
	return myersLineDiffWithLimit(a, b, -1).ops
}

// myersLineDiffWithLimit computes exact added/removed line counts and, when requested,
// the minimal edit script using a flat triangular trace buffer.
//
// maxTraceD controls trace recording and edit-script reconstruction:
//   - maxTraceD < 0: record trace up to myersHardCapD and always build ops (including fallback).
//   - maxTraceD == 0: trace-free counting only (never allocates trace or ops).
//   - maxTraceD > 0: record trace up to min(maxTraceD, maxD) and build ops only when
//     total edit distance is <= maxTraceD.
func myersLineDiffWithLimit(a, b []string, maxTraceD int) myersResult {
	return myersLineDiffWithHint(a, b, maxTraceD, maxTraceD)
}

// myersLineDiffWithHint is like myersLineDiffWithLimit, accepting traceHintD as an
// initial capacity hint for the triangular trace buffer without changing fallback semantics.
func myersLineDiffWithHint(a, b []string, maxTraceD, traceHintD int) myersResult {
	// Trim common prefix and suffix first for speed.
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	aEnd, bEnd := len(a), len(b)
	for aEnd > prefix && bEnd > prefix && a[aEnd-1] == b[bEnd-1] {
		aEnd--
		bEnd--
	}

	midA := a[prefix:aEnd]
	midB := b[prefix:bEnd]
	n, m := len(midA), len(midB)

	alwaysBuildOps := maxTraceD < 0
	buildSimpleOps := func(kind diffOpKind, mid []string) []diffOp {
		ops := make([]diffOp, 0, len(a)+len(mid))
		for i := range prefix {
			ops = append(ops, diffOp{opEqual, a[i]})
		}
		for _, l := range mid {
			ops = append(ops, diffOp{kind, l})
		}
		for i := aEnd; i < len(a); i++ {
			ops = append(ops, diffOp{opEqual, a[i]})
		}
		return ops
	}
	buildFallback := func() myersResult {
		res := myersResult{added: m, removed: n}
		if !alwaysBuildOps {
			return res
		}
		// Fallback when file underwent a massive rewrite (>1500 line edits).
		ops := make([]diffOp, 0, len(a)+len(b))
		for i := range prefix {
			ops = append(ops, diffOp{opEqual, a[i]})
		}
		for _, l := range midA {
			ops = append(ops, diffOp{opDelete, l})
		}
		for _, l := range midB {
			ops = append(ops, diffOp{opInsert, l})
		}
		for i := aEnd; i < len(a); i++ {
			ops = append(ops, diffOp{opEqual, a[i]})
		}
		res.ops = ops
		res.hasOps = true
		return res
	}

	if n == 0 && m == 0 {
		if !alwaysBuildOps {
			return myersResult{}
		}
		ops := make([]diffOp, 0, len(a))
		for i := range a {
			ops = append(ops, diffOp{opEqual, a[i]})
		}
		return myersResult{ops: ops, hasOps: true}
	}
	if n == 0 {
		res := myersResult{added: m}
		if alwaysBuildOps || (maxTraceD > 0 && m <= maxTraceD) {
			res.ops = buildSimpleOps(opInsert, midB)
			res.hasOps = true
		}
		return res
	}
	if m == 0 {
		res := myersResult{removed: n}
		if alwaysBuildOps || (maxTraceD > 0 && n <= maxTraceD) {
			res.ops = buildSimpleOps(opDelete, midA)
			res.hasOps = true
		}
		return res
	}

	maxD := min(n+m, myersHardCapD)
	// Exact lower bound: edit distance D >= |n - m|.
	diffLen := n - m
	if diffLen < 0 {
		diffLen = -diffLen
	}
	if diffLen > maxD {
		return buildFallback()
	}

	traceLimit := maxTraceD
	if traceLimit < 0 || traceLimit > maxD {
		traceLimit = maxD
	}
	maxEntries := traceLimit * (traceLimit + 1) / 2
	initTraceCap := 0
	if traceLimit > 0 {
		initTraceCap = 64
		if traceHintD > 0 {
			hintD := min(traceHintD, traceLimit)
			hintEntries := hintD * (hintD + 1) / 2
			initTraceCap = max(initTraceCap, hintEntries)
		}
		initTraceCap = min(initTraceCap, min(maxEntries, 4096))
	}

	if n <= math.MaxInt32 {
		vLen := 2*maxD + 1
		vBuf := myersVPool.Get().(*myersInt32Buf)
		if cap(vBuf.s) < vLen {
			vBuf.s = make([]int32, vLen)
		}
		v := vBuf.s[:vLen]
		offset := maxD
		lastD := -1
		defer func() {
			if lastD >= 0 {
				clear(v[offset-lastD : offset+lastD+1])
			}
			if cap(vBuf.s) <= myersMaxPooledVCap {
				myersVPool.Put(vBuf)
			}
		}()

		var traceBuf *myersInt32Buf
		var trace []int32
		if traceLimit > 0 {
			traceBuf = myersTracePool.Get().(*myersInt32Buf)
			if cap(traceBuf.s) < initTraceCap {
				traceBuf.s = make([]int32, 0, initTraceCap)
			}
			trace = traceBuf.s[:0]
			defer func() {
				if cap(trace) <= myersMaxPooledTraceCap {
					traceBuf.s = trace[:0]
					myersTracePool.Put(traceBuf)
				}
			}()
		}

		var foundD int
		foundD, lastD, trace = myersForward(midA, midB, maxD, traceLimit, maxEntries, v, trace)
		if foundD < 0 {
			return buildFallback()
		}
		return myersBuildResult(a, midA, midB, prefix, aEnd, foundD, traceLimit, alwaysBuildOps, trace)
	}

	// Fallback path for n > math.MaxInt32 using int entries.
	v := make([]int, 2*maxD+1)
	var trace []int
	if traceLimit > 0 {
		trace = make([]int, 0, initTraceCap)
	}
	foundD, _, trace := myersForward(midA, midB, maxD, traceLimit, maxEntries, v, trace)
	if foundD < 0 {
		return buildFallback()
	}
	return myersBuildResult(a, midA, midB, prefix, aEnd, foundD, traceLimit, alwaysBuildOps, trace)
}

func myersForward[T int32 | int](midA, midB []string, maxD, traceLimit, maxEntries int, v, trace []T) (foundD, lastD int, outTrace []T) {
	n, m := len(midA), len(midB)
	offset := maxD
	foundD = -1
	lastD = -1

	for d := 0; d <= maxD; d++ {
		lastD = d
		if d >= 1 && d <= traceLimit {
			base := len(trace)
			need := base + d
			if need > cap(trace) {
				newCap := min(max(cap(trace)*2, need), maxEntries)
				grown := make([]T, base, newCap)
				copy(grown, trace)
				trace = grown
			}
			trace = trace[:need]
			dst := trace[base:need]
			j := 0
			for k := -(d - 1); k <= d-1; k += 2 {
				dst[j] = v[offset+k]
				j++
			}
		}
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = int(v[offset+k+1])
			} else {
				x = int(v[offset+k-1]) + 1
			}
			y := x - k
			for x < n && y < m && midA[x] == midB[y] {
				x++
				y++
			}
			v[offset+k] = T(x)
			if x >= n && y >= m {
				foundD = d
				break
			}
		}
		if foundD >= 0 {
			break
		}
		if d == myersEarlyAbortProbeD && n+m > maxD {
			minCommon := (n + m - maxD + 1) / 2
			if !hasEnoughCommonLines(midA, midB, minCommon) {
				break
			}
		}
	}
	return foundD, lastD, trace
}

func myersBuildResult[T int32 | int](a, midA, midB []string, prefix, aEnd, foundD, traceLimit int, alwaysBuildOps bool, trace []T) myersResult {
	n, m := len(midA), len(midB)
	added := (foundD + m - n) / 2
	removed := (foundD + n - m) / 2
	res := myersResult{added: added, removed: removed}
	if !alwaysBuildOps && foundD > traceLimit {
		return res
	}

	// Backtrack edit script directly into ops from compact triangular trace.
	ops := make([]diffOp, len(a)+added)
	for i := range prefix {
		ops[i] = diffOp{opEqual, a[i]}
	}
	midEnd := prefix + n + added
	pos := midEnd
	x, y := n, m
	for d := foundD; d > 0; d-- {
		base := d * (d - 1) / 2
		k := x - y
		var prevK int
		if k == -d || (k != d && trace[base+(k-1+d-1)/2] < trace[base+(k+1+d-1)/2]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := int(trace[base+(prevK+d-1)/2])
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			x--
			y--
			pos--
			ops[pos] = diffOp{opEqual, midA[x]}
		}
		if x == prevX {
			y--
			pos--
			ops[pos] = diffOp{opInsert, midB[y]}
		} else {
			x--
			pos--
			ops[pos] = diffOp{opDelete, midA[x]}
		}
	}
	for x > 0 && y > 0 {
		x--
		y--
		pos--
		ops[pos] = diffOp{opEqual, midA[x]}
	}
	for i, j := aEnd, midEnd; i < len(a); i, j = i+1, j+1 {
		ops[j] = diffOp{opEqual, a[i]}
	}
	res.ops = ops
	res.hasOps = true
	return res
}

type myersEdit[T int32 | int] struct {
	oldIdx T
	newIdx T
	kind   diffOpKind
}

type myersDiffFormatResult struct {
	diff    string
	added   int
	removed int
	hasDiff bool
}

// myersFormatUnifiedDiff computes exact added/removed line counts and formats
// unified diff hunks directly from oldLines (a) and newLines (b) without
// materializing an O(N+D) []diffOp slice.
//
// maxTraceD controls trace recording and formatting:
//   - maxTraceD < 0: record trace up to myersHardCapD and always format (including fallback).
//   - maxTraceD == 0: trace-free counting only (never allocates trace or formats).
//   - maxTraceD > 0: record trace up to min(maxTraceD, maxD) and format only when
//     total edit distance is <= maxTraceD.
func myersFormatUnifiedDiff(path string, a, b []string, maxTraceD, maxDiffLines, baseLine int) myersDiffFormatResult {
	// Trim common prefix and suffix first for speed.
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	aEnd, bEnd := len(a), len(b)
	for aEnd > prefix && bEnd > prefix && a[aEnd-1] == b[bEnd-1] {
		aEnd--
		bEnd--
	}

	midA := a[prefix:aEnd]
	midB := b[prefix:bEnd]
	n, m := len(midA), len(midB)

	alwaysFormat := maxTraceD < 0
	buildFallback := func() myersDiffFormatResult {
		res := myersDiffFormatResult{added: m, removed: n}
		if !alwaysFormat {
			return res
		}
		res.diff = formatSingleBlockDiff(path, a, b, prefix, aEnd, bEnd, maxDiffLines, baseLine)
		res.hasDiff = true
		return res
	}

	if n == 0 && m == 0 {
		return myersDiffFormatResult{hasDiff: alwaysFormat}
	}
	if n == 0 {
		res := myersDiffFormatResult{added: m}
		if alwaysFormat || (maxTraceD > 0 && m <= maxTraceD) {
			res.diff = formatSingleBlockDiff(path, a, b, prefix, aEnd, bEnd, maxDiffLines, baseLine)
			res.hasDiff = true
		}
		return res
	}
	if m == 0 {
		res := myersDiffFormatResult{removed: n}
		if alwaysFormat || (maxTraceD > 0 && n <= maxTraceD) {
			res.diff = formatSingleBlockDiff(path, a, b, prefix, aEnd, bEnd, maxDiffLines, baseLine)
			res.hasDiff = true
		}
		return res
	}

	maxD := min(n+m, myersHardCapD)
	// Exact lower bound: edit distance D >= |n - m|.
	diffLen := n - m
	if diffLen < 0 {
		diffLen = -diffLen
	}
	if diffLen > maxD {
		return buildFallback()
	}

	traceLimit := maxTraceD
	if traceLimit < 0 || traceLimit > maxD {
		traceLimit = maxD
	}
	maxEntries := traceLimit * (traceLimit + 1) / 2
	initTraceCap := 0
	if traceLimit > 0 {
		initTraceCap = 64
		if maxTraceD > 0 {
			hintD := min(maxTraceD, traceLimit)
			hintEntries := hintD * (hintD + 1) / 2
			initTraceCap = max(initTraceCap, hintEntries)
		}
		initTraceCap = min(initTraceCap, min(maxEntries, 4096))
	}

	if len(a) <= math.MaxInt32 && len(b) <= math.MaxInt32 {
		vLen := 2*maxD + 1
		vBuf := myersVPool.Get().(*myersInt32Buf)
		if cap(vBuf.s) < vLen {
			vBuf.s = make([]int32, vLen)
		}
		v := vBuf.s[:vLen]
		offset := maxD
		lastD := -1
		defer func() {
			if lastD >= 0 {
				clear(v[offset-lastD : offset+lastD+1])
			}
			if cap(vBuf.s) <= myersMaxPooledVCap {
				myersVPool.Put(vBuf)
			}
		}()

		var traceBuf *myersInt32Buf
		var trace []int32
		if traceLimit > 0 {
			traceBuf = myersTracePool.Get().(*myersInt32Buf)
			if cap(traceBuf.s) < initTraceCap {
				traceBuf.s = make([]int32, 0, initTraceCap)
			}
			trace = traceBuf.s[:0]
			defer func() {
				if cap(trace) <= myersMaxPooledTraceCap {
					traceBuf.s = trace[:0]
					myersTracePool.Put(traceBuf)
				}
			}()
		}

		var foundD int
		foundD, lastD, trace = myersForward(midA, midB, maxD, traceLimit, maxEntries, v, trace)
		if foundD < 0 {
			return buildFallback()
		}
		return myersBuildUnifiedDiff(path, a, b, n, m, prefix, foundD, traceLimit, maxDiffLines, baseLine, alwaysFormat, trace)
	}

	// Fallback path for len(a) > math.MaxInt32 || len(b) > math.MaxInt32 using int entries.
	v := make([]int, 2*maxD+1)
	var trace []int
	if traceLimit > 0 {
		trace = make([]int, 0, initTraceCap)
	}
	foundD, _, trace := myersForward(midA, midB, maxD, traceLimit, maxEntries, v, trace)
	if foundD < 0 {
		return buildFallback()
	}
	return myersBuildUnifiedDiff(path, a, b, n, m, prefix, foundD, traceLimit, maxDiffLines, baseLine, alwaysFormat, trace)
}

func myersBuildUnifiedDiff[T int32 | int](path string, oldLines, newLines []string, n, m, prefix, foundD, traceLimit, maxDiffLines, baseLine int, alwaysFormat bool, trace []T) myersDiffFormatResult {
	added := (foundD + m - n) / 2
	removed := (foundD + n - m) / 2
	res := myersDiffFormatResult{added: added, removed: removed}
	if !alwaysFormat && foundD > traceLimit {
		return res
	}
	if foundD == 0 {
		res.hasDiff = true
		return res
	}

	// Backtrack only the foundD non-equal edit events in O(D) without allocating opEqual entries.
	var stackEdits [64]myersEdit[T]
	var edits []myersEdit[T]
	if foundD <= len(stackEdits) {
		edits = stackEdits[:foundD]
	} else {
		edits = make([]myersEdit[T], foundD)
	}

	x, y := n, m
	for d := foundD; d > 0; d-- {
		base := d * (d - 1) / 2
		k := x - y
		var prevK int
		var kind diffOpKind
		if k == -d || (k != d && trace[base+(k-1+d-1)/2] < trace[base+(k+1+d-1)/2]) {
			prevK = k + 1
			kind = opInsert
		} else {
			prevK = k - 1
			kind = opDelete
		}
		prevX := int(trace[base+(prevK+d-1)/2])
		prevY := prevX - prevK
		edits[d-1] = myersEdit[T]{
			oldIdx: T(prefix + prevX),
			newIdx: T(prefix + prevY),
			kind:   kind,
		}
		x, y = prevX, prevY
	}

	res.diff = formatUnifiedDiffFromEdits(path, oldLines, newLines, edits, maxDiffLines, baseLine)
	res.hasDiff = true
	return res
}

func writeDiffFileHeader(b *strings.Builder, path string) {
	b.WriteString("--- a/")
	b.WriteString(path)
	b.WriteString("\n+++ b/")
	b.WriteString(path)
	b.WriteByte('\n')
}

func writeDiffHunkHeader(b *strings.Builder, oStart, oCount, nStart, nCount int) {
	var buf [64]byte
	p := append(buf[:0], "@@ -"...)
	p = strconv.AppendInt(p, int64(oStart), 10)
	p = append(p, ',')
	p = strconv.AppendInt(p, int64(oCount), 10)
	p = append(p, " +"...)
	p = strconv.AppendInt(p, int64(nStart), 10)
	p = append(p, ',')
	p = strconv.AppendInt(p, int64(nCount), 10)
	p = append(p, " @@\n"...)
	b.Write(p)
}

func writeDiffOmittedFooter(b *strings.Builder, omitted int) {
	var buf [64]byte
	p := append(buf[:0], "... ("...)
	p = strconv.AppendInt(p, int64(omitted), 10)
	p = append(p, " more changed lines omitted)\n"...)
	b.Write(p)
}

// formatSingleBlockDiff formats a single contiguous delete/insert block (pure insert,
// pure delete, or massive-rewrite fallback) directly from oldLines and newLines.
func formatSingleBlockDiff(path string, oldLines, newLines []string, prefix, aEnd, bEnd, maxDiffLines, baseLine int) string {
	if aEnd == prefix && bEnd == prefix {
		return ""
	}
	if maxDiffLines <= 0 {
		maxDiffLines = 60
	}
	baseLine = max(baseLine, 1)

	const ctxLines = 3
	leadCtx := min(prefix, ctxLines)
	trailCtx := min(len(oldLines)-aEnd, ctxLines)
	oldStart := prefix - leadCtx
	newStart := prefix - leadCtx
	oldEnd := aEnd + trailCtx
	newEnd := bEnd + trailCtx

	var b strings.Builder
	b.Grow(128 + 2*len(path))
	writeDiffFileHeader(&b, path)
	writeDiffHunkHeader(&b, baseLine+oldStart, oldEnd-oldStart, baseLine+newStart, newEnd-newStart)

	shownChanged := 0
	omittedChanged := 0
	for i := oldStart; i < prefix; i++ {
		b.WriteByte(' ')
		b.WriteString(oldLines[i])
		b.WriteByte('\n')
	}
	for i := prefix; i < aEnd; i++ {
		if shownChanged < maxDiffLines {
			b.WriteByte('-')
			b.WriteString(oldLines[i])
			b.WriteByte('\n')
		} else {
			omittedChanged++
		}
		shownChanged++
	}
	for i := prefix; i < bEnd; i++ {
		if shownChanged < maxDiffLines {
			b.WriteByte('+')
			b.WriteString(newLines[i])
			b.WriteByte('\n')
		} else {
			omittedChanged++
		}
		shownChanged++
	}
	for i := aEnd; i < oldEnd; i++ {
		if shownChanged <= maxDiffLines {
			b.WriteByte(' ')
			b.WriteString(oldLines[i])
			b.WriteByte('\n')
		}
	}
	if omittedChanged > 0 {
		writeDiffOmittedFooter(&b, omittedChanged)
	}
	return b.String()
}

// formatUnifiedDiffFromEdits formats sorted non-equal Myers edit events as a compact
// multi-hunk unified diff directly from oldLines and newLines.
func formatUnifiedDiffFromEdits[T int32 | int](path string, oldLines, newLines []string, edits []myersEdit[T], maxDiffLines, baseLine int) string {
	if len(edits) == 0 {
		return ""
	}
	if maxDiffLines <= 0 {
		maxDiffLines = 60
	}
	baseLine = max(baseLine, 1)

	const ctxLines = 3
	var b strings.Builder
	b.Grow(256 + 2*len(path))
	writeDiffFileHeader(&b, path)

	shownChanged := 0
	omittedChanged := 0

	for hStart := 0; hStart < len(edits); {
		hEnd := hStart + 1
		for hEnd < len(edits) {
			prev := edits[hEnd-1]
			prevAfterOld := int(prev.oldIdx)
			if prev.kind == opDelete {
				prevAfterOld++
			}
			if int(edits[hEnd].oldIdx)-prevAfterOld > 2*ctxLines {
				break
			}
			hEnd++
		}

		first := edits[hStart]
		last := edits[hEnd-1]
		leadCtx := min(int(first.oldIdx), ctxLines)
		oldStart := int(first.oldIdx) - leadCtx
		newStart := int(first.newIdx) - leadCtx

		lastAfterOld := int(last.oldIdx)
		lastAfterNew := int(last.newIdx)
		if last.kind == opDelete {
			lastAfterOld++
		} else {
			lastAfterNew++
		}
		trailCtx := min(len(oldLines)-lastAfterOld, ctxLines)
		oldEnd := lastAfterOld + trailCtx
		newEnd := lastAfterNew + trailCtx

		writeDiffHunkHeader(&b, baseLine+oldStart, oldEnd-oldStart, baseLine+newStart, newEnd-newStart)

		curOld := oldStart
		for i := hStart; i < hEnd; i++ {
			e := edits[i]
			targetOld := int(e.oldIdx)
			for ; curOld < targetOld; curOld++ {
				if shownChanged <= maxDiffLines {
					b.WriteByte(' ')
					b.WriteString(oldLines[curOld])
					b.WriteByte('\n')
				}
			}
			if e.kind == opDelete {
				if shownChanged < maxDiffLines {
					b.WriteByte('-')
					b.WriteString(oldLines[targetOld])
					b.WriteByte('\n')
				} else {
					omittedChanged++
				}
				shownChanged++
				curOld++
			} else {
				if shownChanged < maxDiffLines {
					b.WriteByte('+')
					b.WriteString(newLines[int(e.newIdx)])
					b.WriteByte('\n')
				} else {
					omittedChanged++
				}
				shownChanged++
			}
		}
		for ; curOld < oldEnd; curOld++ {
			if shownChanged <= maxDiffLines {
				b.WriteByte(' ')
				b.WriteString(oldLines[curOld])
				b.WriteByte('\n')
			}
		}

		hStart = hEnd
	}

	if omittedChanged > 0 {
		writeDiffOmittedFooter(&b, omittedChanged)
	}
	return b.String()
}

// formatDiffStat formats precomputed line counts as a one-line summary like "src/app.js (+2/-1 lines)".
func formatDiffStat(path string, added, removed int) string {
	if added == 0 && removed == 0 {
		return ""
	}
	return fmt.Sprintf("%s (+%d/-%d lines)", path, added, removed)
}

const trimCommonChunkSize = 256

// trimCommonLineWindowBytes trims identical leading and trailing lines from orig and cur,
// preserving up to ctxLines unchanged lines on each side of the changed region.
// baseLine is the 1-based line number of the first line in the returned slices.
func trimCommonLineWindowBytes(orig, cur []byte, ctxLines int) (origWin, curWin []byte, baseLine int) {
	minLen := min(len(orig), len(cur))
	diffStart := 0
	for diffStart+trimCommonChunkSize <= minLen &&
		bytes.Equal(orig[diffStart:diffStart+trimCommonChunkSize], cur[diffStart:diffStart+trimCommonChunkSize]) {
		diffStart += trimCommonChunkSize
	}
	for diffStart < minLen && orig[diffStart] == cur[diffStart] {
		diffStart++
	}
	if diffStart == len(orig) && diffStart == len(cur) {
		return nil, nil, 1
	}
	// Walk back to the start of the first differing line.
	lineStart := bytes.LastIndexByte(orig[:diffStart], '\n') + 1
	winStart := lineStart
	for i := 0; i < ctxLines && winStart > 0; i++ {
		prevNL := bytes.LastIndexByte(orig[:winStart-1], '\n')
		if prevNL < 0 {
			winStart = 0
			break
		}
		winStart = prevNL + 1
	}
	baseLine = 1
	if winStart > 0 {
		baseLine += bytes.Count(orig[:winStart], []byte{'\n'})
	}

	// Find longest common suffix starting at or after lineStart in both slices.
	origRem := len(orig) - lineStart
	curRem := len(cur) - lineStart
	maxSuffix := min(origRem, curRem)
	suffixLen := 0
	for suffixLen+trimCommonChunkSize <= maxSuffix &&
		bytes.Equal(
			orig[len(orig)-suffixLen-trimCommonChunkSize:len(orig)-suffixLen],
			cur[len(cur)-suffixLen-trimCommonChunkSize:len(cur)-suffixLen],
		) {
		suffixLen += trimCommonChunkSize
	}
	for suffixLen < maxSuffix && orig[len(orig)-1-suffixLen] == cur[len(cur)-1-suffixLen] {
		suffixLen++
	}

	origWinEnd := len(orig)
	curWinEnd := len(cur)
	if suffixLen > 0 {
		origCut := len(orig) - suffixLen
		curCut := len(cur) - suffixLen
		// Align cut to a newline separator belonging to the common suffix.
		// If origCut-1 and curCut-1 are both '\n' (and >= winStart), the common suffix
		// already begins on a line boundary; otherwise advance to the first '\n' inside the suffix.
		sepOffset := -1
		if origCut > winStart && curCut > winStart && orig[origCut-1] == '\n' && cur[curCut-1] == '\n' {
			sepOffset = -1
		} else {
			nl := bytes.IndexByte(orig[origCut:], '\n')
			if nl < 0 {
				return orig[winStart:], cur[winStart:], baseLine
			}
			sepOffset = nl
		}
		// sepPos is the index of the '\n' immediately before the identical suffix lines.
		origSep := origCut + sepOffset
		curSep := curCut + sepOffset
		if origSep >= winStart && curSep >= winStart {
			// Keep up to ctxLines identical lines after origSep/curSep.
			pos := origSep
			kept := 0
			for kept < ctxLines {
				nextNL := bytes.IndexByte(orig[pos+1:], '\n')
				if nextNL < 0 {
					// Fewer than ctxLines+1 trailing lines remain; include to end of slice.
					return orig[winStart:], cur[winStart:], baseLine
				}
				pos += 1 + nextNL
				kept++
			}
			delta := pos - origSep
			origWinEnd = origSep + delta
			curWinEnd = curSep + delta
		}
	}

	return orig[winStart:origWinEnd], cur[winStart:curWinEnd], baseLine
}

// formatSimpleDiffFromOpsWithOffset formats a precomputed edit script as a compact multi-hunk
// unified diff where the first op starts at 1-based line number baseLine.
func formatSimpleDiffFromOpsWithOffset(path string, ops []diffOp, maxDiffLines int, baseLine int) string {
	if maxDiffLines <= 0 {
		maxDiffLines = 60
	}
	baseLine = max(baseLine, 1)

	// Identify non-equal ranges and group hunks separated by <= 6 equal lines.
	const ctxLines = 3
	type hunkRange struct{ start, end int }
	var hunks []hunkRange
	for i, op := range ops {
		if op.kind == opEqual {
			continue
		}
		s := max(i-ctxLines, 0)
		e := min(i+ctxLines+1, len(ops))
		if len(hunks) > 0 && s <= hunks[len(hunks)-1].end {
			if e > hunks[len(hunks)-1].end {
				hunks[len(hunks)-1].end = e
			}
		} else {
			hunks = append(hunks, hunkRange{s, e})
		}
	}
	if len(hunks) == 0 {
		return ""
	}

	var b strings.Builder
	fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", path, path)
	shownChanged := 0
	omittedChanged := 0
	oLine, nLine := baseLine, baseLine
	idx := 0

	for _, h := range hunks {
		// All ops outside hunks are opEqual, so advancing across gaps increments both line numbers equally.
		if gap := h.start - idx; gap > 0 {
			oLine += gap
			nLine += gap
		}
		oStart, nStart := oLine, nLine
		oCount, nCount := 0, 0
		for i := h.start; i < h.end; i++ {
			switch ops[i].kind {
			case opEqual:
				oCount++
				nCount++
			case opDelete:
				oCount++
			case opInsert:
				nCount++
			}
		}
		oLine += oCount
		nLine += nCount
		idx = h.end

		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oStart, oCount, nStart, nCount)
		for i := h.start; i < h.end; i++ {
			op := ops[i]
			switch op.kind {
			case opEqual:
				if shownChanged <= maxDiffLines {
					b.WriteByte(' ')
					b.WriteString(op.line)
					b.WriteByte('\n')
				}
			case opDelete:
				if shownChanged < maxDiffLines {
					b.WriteByte('-')
					b.WriteString(op.line)
					b.WriteByte('\n')
				} else {
					omittedChanged++
				}
				shownChanged++
			case opInsert:
				if shownChanged < maxDiffLines {
					b.WriteByte('+')
					b.WriteString(op.line)
					b.WriteByte('\n')
				} else {
					omittedChanged++
				}
				shownChanged++
			}
		}
	}
	if omittedChanged > 0 {
		fmt.Fprintf(&b, "... (%d more changed lines omitted)\n", omittedChanged)
	}
	return b.String()
}
