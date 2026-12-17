package main

import (
	"bytes"
	"fmt"
	"math"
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
)

type myersInt32Buf struct {
	s []int32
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
)

// hasEnoughCommonLines reports whether the multiset intersection size of a and b
// is at least minCommon. Since LCS(a, b) <= multiset intersection size, returning
// false proves that the minimum edit distance n + m - 2*LCS exceeds maxD.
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
	counts := make(map[string]int, len(small))
	for _, line := range small {
		counts[line]++
	}
	common := 0
	for i, line := range large {
		if c := counts[line]; c > 0 {
			counts[line] = c - 1
			common++
			if common >= minCommon {
				return true
			}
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
		for i := 0; i < prefix; i++ {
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
		for i := 0; i < prefix; i++ {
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
			if hintEntries > initTraceCap {
				initTraceCap = hintEntries
			}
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

	// Backtrack edit script from compact triangular trace.
	ops := make([]diffOp, 0, len(a)+added)
	for i := 0; i < prefix; i++ {
		ops = append(ops, diffOp{opEqual, a[i]})
	}
	midOps := make([]diffOp, 0, n+added)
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
			midOps = append(midOps, diffOp{opEqual, midA[x]})
		}
		if x == prevX {
			y--
			midOps = append(midOps, diffOp{opInsert, midB[y]})
		} else {
			x--
			midOps = append(midOps, diffOp{opDelete, midA[x]})
		}
	}
	for x > 0 && y > 0 {
		x--
		y--
		midOps = append(midOps, diffOp{opEqual, midA[x]})
	}
	// Reverse midOps into ops.
	for i := len(midOps) - 1; i >= 0; i-- {
		ops = append(ops, midOps[i])
	}
	for i := aEnd; i < len(a); i++ {
		ops = append(ops, diffOp{opEqual, a[i]})
	}
	res.ops = ops
	res.hasOps = true
	return res
}

// diffStats returns exact added and removed line counts across all hunks.
func diffStats(oldText, newText string) (added, removed int) {
	if oldText == newText {
		return 0, 0
	}
	res := myersLineDiffWithLimit(strings.Split(oldText, "\n"), strings.Split(newText, "\n"), 0)
	return res.added, res.removed
}

// formatDiffStat formats precomputed line counts as a one-line summary like "src/app.js (+2/-1 lines)".
func formatDiffStat(path string, added, removed int) string {
	if added == 0 && removed == 0 {
		return ""
	}
	return fmt.Sprintf("%s (+%d/-%d lines)", path, added, removed)
}

// trimCommonLineWindowBytes trims identical leading and trailing lines from orig and cur,
// preserving up to ctxLines unchanged lines on each side of the changed region.
// baseLine is the 1-based line number of the first line in the returned slices.
func trimCommonLineWindowBytes(orig, cur []byte, ctxLines int) (origWin, curWin []byte, baseLine int) {
	if bytes.Equal(orig, cur) {
		return nil, nil, 1
	}
	minLen := min(len(orig), len(cur))
	diffStart := 0
	for diffStart < minLen && orig[diffStart] == cur[diffStart] {
		diffStart++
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

// makeSimpleDiff produces a compact multi-hunk unified diff with 3 lines of context per hunk.
func makeSimpleDiff(path, oldText, newText string, maxDiffLines int) string {
	if oldText == newText {
		return ""
	}
	hintD := maxDiffLines
	if hintD <= 0 {
		hintD = 60
	}
	ops := myersLineDiffWithHint(strings.Split(oldText, "\n"), strings.Split(newText, "\n"), -1, hintD).ops
	return formatSimpleDiffFromOps(path, ops, maxDiffLines)
}

// formatSimpleDiffFromOps formats a precomputed edit script as a compact multi-hunk unified diff.
func formatSimpleDiffFromOps(path string, ops []diffOp, maxDiffLines int) string {
	return formatSimpleDiffFromOpsWithOffset(path, ops, maxDiffLines, 1)
}

// formatSimpleDiffFromOpsWithOffset formats a precomputed edit script as a compact multi-hunk
// unified diff where the first op starts at 1-based line number baseLine.
func formatSimpleDiffFromOpsWithOffset(path string, ops []diffOp, maxDiffLines int, baseLine int) string {
	if maxDiffLines <= 0 {
		maxDiffLines = 60
	}
	if baseLine < 1 {
		baseLine = 1
	}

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

	// Precompute 1-based old/new line numbers at each op index.
	oldPos := make([]int, len(ops)+1)
	newPos := make([]int, len(ops)+1)
	oLine, nLine := baseLine, baseLine
	for i, op := range ops {
		oldPos[i] = oLine
		newPos[i] = nLine
		switch op.kind {
		case opEqual:
			oLine++
			nLine++
		case opDelete:
			oLine++
		case opInsert:
			nLine++
		}
	}
	oldPos[len(ops)] = oLine
	newPos[len(ops)] = nLine

	var b strings.Builder
	fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", path, path)
	shownChanged := 0
	omittedChanged := 0

	for _, h := range hunks {
		oStart := oldPos[h.start]
		nStart := newPos[h.start]
		oCount := oldPos[h.end] - oStart
		nCount := newPos[h.end] - nStart
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oStart, oCount, nStart, nCount)
		for i := h.start; i < h.end; i++ {
			op := ops[i]
			switch op.kind {
			case opEqual:
				if shownChanged <= maxDiffLines {
					b.WriteString(" " + op.line + "\n")
				}
			case opDelete:
				if shownChanged < maxDiffLines {
					b.WriteString("-" + op.line + "\n")
				} else {
					omittedChanged++
				}
				shownChanged++
			case opInsert:
				if shownChanged < maxDiffLines {
					b.WriteString("+" + op.line + "\n")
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
