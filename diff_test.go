package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// referenceMyersLineDiff is the original full-slice-cloning Myers implementation,
// kept in tests to verify byte-for-byte output equivalence.
func referenceMyersLineDiff(a, b []string) []diffOp {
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

	ops := make([]diffOp, 0, len(a)+len(b))
	for i := 0; i < prefix; i++ {
		ops = append(ops, diffOp{opEqual, a[i]})
	}

	if n == 0 && m == 0 {
		for i := aEnd; i < len(a); i++ {
			ops = append(ops, diffOp{opEqual, a[i]})
		}
		return ops
	}
	if n == 0 {
		for _, l := range midB {
			ops = append(ops, diffOp{opInsert, l})
		}
		for i := aEnd; i < len(a); i++ {
			ops = append(ops, diffOp{opEqual, a[i]})
		}
		return ops
	}
	if m == 0 {
		for _, l := range midA {
			ops = append(ops, diffOp{opDelete, l})
		}
		for i := aEnd; i < len(a); i++ {
			ops = append(ops, diffOp{opEqual, a[i]})
		}
		return ops
	}

	maxD := n + m
	const hardCapD = 1500
	if maxD > hardCapD {
		maxD = hardCapD
	}
	offset := maxD
	v := make([]int, 2*maxD+1)
	trace := make([][]int, 0, 64)

	foundD := -1
	for d := 0; d <= maxD; d++ {
		snap := make([]int, len(v))
		copy(snap, v)
		trace = append(trace, snap)
		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < n && y < m && midA[x] == midB[y] {
				x++
				y++
			}
			v[offset+k] = x
			if x >= n && y >= m {
				foundD = d
				break
			}
		}
		if foundD >= 0 {
			break
		}
	}

	if foundD < 0 {
		for _, l := range midA {
			ops = append(ops, diffOp{opDelete, l})
		}
		for _, l := range midB {
			ops = append(ops, diffOp{opInsert, l})
		}
	} else {
		midOps := make([]diffOp, 0, n+m)
		x, y := n, m
		for d := foundD; d > 0; d-- {
			prevV := trace[d]
			k := x - y
			var prevK int
			if k == -d || (k != d && prevV[offset+k-1] < prevV[offset+k+1]) {
				prevK = k + 1
			} else {
				prevK = k - 1
			}
			prevX := prevV[offset+prevK]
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
		for i := len(midOps) - 1; i >= 0; i-- {
			ops = append(ops, midOps[i])
		}
	}

	for i := aEnd; i < len(a); i++ {
		ops = append(ops, diffOp{opEqual, a[i]})
	}
	return ops
}

func referenceDiffStats(oldText, newText string) (added, removed int) {
	if oldText == newText {
		return 0, 0
	}
	for _, op := range referenceMyersLineDiff(strings.Split(oldText, "\n"), strings.Split(newText, "\n")) {
		switch op.kind {
		case opInsert:
			added++
		case opDelete:
			removed++
		}
	}
	return added, removed
}

// diffStats returns exact added and removed line counts across all hunks.
func diffStats(oldText, newText string) (added, removed int) {
	if oldText == newText {
		return 0, 0
	}
	oldBuf, oldLines := splitLinesPooled(oldText)
	defer putDiffLinesBuf(oldBuf)
	newBuf, newLines := splitLinesPooled(newText)
	defer putDiffLinesBuf(newBuf)
	res := myersLineDiffWithLimit(oldLines, newLines, 0)
	return res.added, res.removed
}

func referenceFormatDiff(mode string, diffBytes *int, rel, oldText, newText string) string {
	switch mode {
	case "none":
		return ""
	case "stat":
		a, r := referenceDiffStats(oldText, newText)
		return formatDiffStat(rel, a, r)
	case "compact":
		if oldText == newText {
			return ""
		}
		return formatSimpleDiffFromOpsWithOffset(rel, referenceMyersLineDiff(strings.Split(oldText, "\n"), strings.Split(newText, "\n")), 20, 1)
	case "full":
		if oldText == newText {
			return ""
		}
		return formatSimpleDiffFromOpsWithOffset(rel, referenceMyersLineDiff(strings.Split(oldText, "\n"), strings.Split(newText, "\n")), 60, 1)
	default:
		added, removed := referenceDiffStats(oldText, newText)
		if added+removed <= 25 && *diffBytes < 2600 {
			var d string
			if oldText != newText {
				d = formatSimpleDiffFromOpsWithOffset(rel, referenceMyersLineDiff(strings.Split(oldText, "\n"), strings.Split(newText, "\n")), 20, 1)
			}
			if *diffBytes+len(d) <= 3200 {
				*diffBytes += len(d)
				return d
			}
		}
		st := formatDiffStat(rel, added, removed)
		*diffBytes += len(st)
		return st
	}
}

func makeNumberedLines(n int, prefix string) []string {
	lines := make([]string, n)
	for i := range n {
		lines[i] = fmt.Sprintf("%s line %04d: payload", prefix, i+1)
	}
	return lines
}

func makeRewritePair(n int) (string, string) {
	oldLines := makeNumberedLines(n, "old")
	newLines := makeNumberedLines(n, "new")
	return strings.Join(oldLines, "\n"), strings.Join(newLines, "\n")
}

func makeSmallFarApartPair(n int) (string, string) {
	oldLines := makeNumberedLines(n, "same")
	newLines := append([]string(nil), oldLines...)
	newLines[5] = "changed top line"
	newLines[n-6] = "changed bottom line"
	return strings.Join(oldLines, "\n"), strings.Join(newLines, "\n")
}

func makeMediumEditPair(n, modifiedLines int) (string, string) {
	oldLines := makeNumberedLines(n, "same")
	newLines := append([]string(nil), oldLines...)
	step := max(n/modifiedLines, 1)
	count := 0
	for i := 0; i < n && count < modifiedLines; i += step {
		newLines[i] = fmt.Sprintf("modified line %04d", i+1)
		count++
	}
	return strings.Join(oldLines, "\n"), strings.Join(newLines, "\n")
}

func TestMyersCompactTraceMatchesReference(t *testing.T) {
	smallOld, smallNew := makeSmallFarApartPair(200)
	medOld, medNew := makeMediumEditPair(400, 100) // D = 200
	capHitOld, capHitNew := makeRewritePair(1600)  // D > 1500

	// Exact hardCapD = 1500 boundary: 750 replaced lines => D = 1500 (still exact Myers).
	exactCapOld := makeNumberedLines(800, "base")
	exactCapNew := append([]string(nil), exactCapOld...)
	for i := range 750 {
		exactCapNew[i] = fmt.Sprintf("rep %04d", i)
	}

	// Just over hardCapD: 751 replaced lines => D = 1502 > 1500 (hits fallback).
	overCapOld := makeNumberedLines(800, "base")
	overCapNew := append([]string(nil), overCapOld...)
	for i := range 751 {
		overCapNew[i] = fmt.Sprintf("rep %04d", i)
	}

	// Asymmetric insert/delete with common prefix and suffix.
	asymOld := strings.Join([]string{"p1", "p2", "a", "b", "c", "d", "e", "s1", "s2"}, "\n")
	asymNew := strings.Join([]string{"p1", "p2", "b", "x", "y", "d", "z", "w", "s1", "s2"}, "\n")

	// Pure insert and pure delete in middle.
	insOld := strings.Join([]string{"head", "tail"}, "\n")
	insNew := strings.Join([]string{"head", "m1", "m2", "m3", "tail"}, "\n")

	cases := []struct {
		name    string
		oldText string
		newText string
	}{
		{"identical_empty", "", ""},
		{"identical_nonempty", "a\nb\nc", "a\nb\nc"},
		{"empty_to_nonempty", "", "a\nb\nc"},
		{"nonempty_to_empty", "a\nb\nc", ""},
		{"single_char_change", "hello", "world"},
		{"pure_insert_middle", insOld, insNew},
		{"pure_delete_middle", insNew, insOld},
		{"asymmetric_hunks", asymOld, asymNew},
		{"small_far_apart", smallOld, smallNew},
		{"medium_d200", medOld, medNew},
		{"exact_hardCapD_1500", strings.Join(exactCapOld, "\n"), strings.Join(exactCapNew, "\n")},
		{"over_hardCapD_1502", strings.Join(overCapOld, "\n"), strings.Join(overCapNew, "\n")},
		{"large_rewrite_1600", capHitOld, capHitNew},
	}

	modes := []string{"none", "stat", "compact", "full", "auto"}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := strings.Split(tc.oldText, "\n")
			b := strings.Split(tc.newText, "\n")

			refOps := referenceMyersLineDiff(a, b)
			gotOps := myersLineDiff(a, b)
			if len(gotOps) != len(refOps) {
				t.Fatalf("ops length mismatch: got %d, want %d", len(gotOps), len(refOps))
			}
			for i := range refOps {
				if gotOps[i] != refOps[i] {
					t.Fatalf("op[%d] mismatch: got %+v, want %+v", i, gotOps[i], refOps[i])
				}
			}

			refAdded, refRemoved := referenceDiffStats(tc.oldText, tc.newText)
			gotAdded, gotRemoved := diffStats(tc.oldText, tc.newText)
			if gotAdded != refAdded || gotRemoved != refRemoved {
				t.Fatalf("diffStats mismatch: got (+%d/-%d), want (+%d/-%d)", gotAdded, gotRemoved, refAdded, refRemoved)
			}

			// Verify maxTraceD = 25 returns exact counts and sets hasOps iff total edits <= 25 (and non-empty).
			res25 := myersLineDiffWithLimit(a, b, 25)
			if res25.added != refAdded || res25.removed != refRemoved {
				t.Fatalf("maxTraceD=25 counts mismatch: got (+%d/-%d), want (+%d/-%d)", res25.added, res25.removed, refAdded, refRemoved)
			}
			if tc.oldText != tc.newText && refAdded+refRemoved <= 25 && !res25.hasOps {
				t.Fatalf("expected hasOps=true for total edits=%d <= 25", refAdded+refRemoved)
			}
			if refAdded+refRemoved > 25 && res25.hasOps {
				t.Fatalf("expected hasOps=false for total edits=%d > 25", refAdded+refRemoved)
			}

			for _, mode := range modes {
				sb := &sandbox{diffMode: mode}
				refBytes := 0
				got := sb.formatDiffBytesWithCache("", "file.txt", []byte(tc.oldText), []byte(tc.newText), false)
				want := referenceFormatDiff(mode, &refBytes, "file.txt", tc.oldText, tc.newText)
				if got != want {
					t.Fatalf("mode=%s output mismatch:\ngot:\n%s\nwant:\n%s", mode, got, want)
				}
				if sb.diffBytes != refBytes {
					t.Fatalf("mode=%s diffBytes mismatch: got %d, want %d", mode, sb.diffBytes, refBytes)
				}
			}
		})
	}
}

func TestHardCapDFallbackCountsAndOutput(t *testing.T) {
	// Construct a rewrite with common prefix (5 lines), 900 deleted midA lines,
	// 1100 inserted midB lines (all distinct so D > 1500), and common suffix (5 lines).
	prefix := makeNumberedLines(5, "prefix")
	midA := makeNumberedLines(900, "oldmid")
	midB := makeNumberedLines(1100, "newmid")
	suffix := makeNumberedLines(5, "suffix")

	a := append(append(append([]string(nil), prefix...), midA...), suffix...)
	b := append(append(append([]string(nil), prefix...), midB...), suffix...)
	oldText := strings.Join(a, "\n")
	newText := strings.Join(b, "\n")

	added, removed := diffStats(oldText, newText)
	if added != len(midB) || removed != len(midA) {
		t.Fatalf("fallback counts mismatch: got (+%d/-%d), want (+%d/-%d)", added, removed, len(midB), len(midA))
	}

	// Verify myersLineDiff fallback emits prefix equal, all midA deletes, all midB inserts, suffix equal.
	ops := myersLineDiff(a, b)
	wantLen := len(prefix) + len(midA) + len(midB) + len(suffix)
	if len(ops) != wantLen {
		t.Fatalf("fallback ops len: got %d, want %d", len(ops), wantLen)
	}
	idx := 0
	for _, l := range prefix {
		if ops[idx].kind != opEqual || ops[idx].line != l {
			t.Fatalf("prefix op[%d] = %+v, want equal %q", idx, ops[idx], l)
		}
		idx++
	}
	for _, l := range midA {
		if ops[idx].kind != opDelete || ops[idx].line != l {
			t.Fatalf("midA op[%d] = %+v, want delete %q", idx, ops[idx], l)
		}
		idx++
	}
	for _, l := range midB {
		if ops[idx].kind != opInsert || ops[idx].line != l {
			t.Fatalf("midB op[%d] = %+v, want insert %q", idx, ops[idx], l)
		}
		idx++
	}
	for _, l := range suffix {
		if ops[idx].kind != opEqual || ops[idx].line != l {
			t.Fatalf("suffix op[%d] = %+v, want equal %q", idx, ops[idx], l)
		}
		idx++
	}

	// Verify compact/full modes match reference output exactly on fallback.
	for _, mode := range []string{"compact", "full", "stat", "auto"} {
		sb := &sandbox{diffMode: mode}
		refBytes := 0
		got := sb.formatDiffBytesWithCache("", "big.txt", []byte(oldText), []byte(newText), false)
		want := referenceFormatDiff(mode, &refBytes, "big.txt", oldText, newText)
		if got != want {
			t.Fatalf("fallback mode=%s mismatch:\ngot:\n%s\nwant:\n%s", mode, got, want)
		}
	}
}

func TestMyersEarlyAbortBoundaries(t *testing.T) {
	pfx := makeNumberedLines(5, "pfx")
	sfx := makeNumberedLines(5, "sfx")

	// 1. abs(n-m) > maxD (delete heavy: n=1600, m=50 -> |n-m|=1550 > 1500).
	delHeavyA := append(append(append([]string(nil), pfx...), makeNumberedLines(1600, "delA")...), sfx...)
	delHeavyB := append(append(append([]string(nil), pfx...), makeNumberedLines(50, "delB")...), sfx...)

	// 2. abs(n-m) > maxD (insert heavy: n=50, m=1600 -> |n-m|=1550 > 1500).
	insHeavyA := append(append(append([]string(nil), pfx...), makeNumberedLines(50, "insA")...), sfx...)
	insHeavyB := append(append(append([]string(nil), pfx...), makeNumberedLines(1600, "insB")...), sfx...)

	// 3. abs(n-m) == maxD (n=10, m=1510, all 10 lines shared in order -> exact D=1500).
	exactDiffLenMidA := makeNumberedLines(10, "shared")
	exactDiffLenMidB := make([]string, 0, 1510)
	for i := range 10 {
		exactDiffLenMidB = append(exactDiffLenMidB, exactDiffLenMidA[i])
		for j := range 150 {
			exactDiffLenMidB = append(exactDiffLenMidB, fmt.Sprintf("extra-%d-%d", i, j))
		}
	}
	exactDiffLenA := append(append(append([]string(nil), pfx...), exactDiffLenMidA...), sfx...)
	exactDiffLenB := append(append(append([]string(nil), pfx...), exactDiffLenMidB...), sfx...)

	// 4. n+m > maxD with exact minCommon = (2000-1500+1)/2 = 250 shared lines in order -> exact D=1500.
	exactCommonA := makeNumberedLines(1000, "a1000")
	exactCommonB := makeNumberedLines(1000, "b1000")
	for i := range 250 {
		shared := fmt.Sprintf("common-ordered-%04d", i)
		exactCommonA[i*4] = shared
		exactCommonB[i*4] = shared
	}

	// 5. n+m > maxD with minCommon - 1 = 249 shared lines in order -> D=1502 > 1500 (aborts at probe).
	overCommonA := append([]string(nil), exactCommonA...)
	overCommonB := append([]string(nil), exactCommonB...)
	overCommonB[0] = "broken-common-0"

	// 6. n+m > maxD with 300 common lines in reverse order (common >= minCommon, but LCS=1 -> D=1998 > 1500).
	revCommonA := makeNumberedLines(1000, "ra")
	revCommonB := makeNumberedLines(1000, "rb")
	for i := range 300 {
		shared := fmt.Sprintf("common-rev-%04d", i)
		revCommonA[i] = shared
		revCommonB[299-i] = shared
	}

	cases := []struct {
		name    string
		oldText string
		newText string
	}{
		{"abs_n_minus_m_over_cap_delete", strings.Join(delHeavyA, "\n"), strings.Join(delHeavyB, "\n")},
		{"abs_n_minus_m_over_cap_insert", strings.Join(insHeavyA, "\n"), strings.Join(insHeavyB, "\n")},
		{"abs_n_minus_m_exact_cap_1500", strings.Join(exactDiffLenA, "\n"), strings.Join(exactDiffLenB, "\n")},
		{"exact_hardCapD_1500_minCommon_250", strings.Join(exactCommonA, "\n"), strings.Join(exactCommonB, "\n")},
		{"over_hardCapD_1502_common_249", strings.Join(overCommonA, "\n"), strings.Join(overCommonB, "\n")},
		{"common_lines_reversed_over_cap", strings.Join(revCommonA, "\n"), strings.Join(revCommonB, "\n")},
	}

	modes := []string{"none", "stat", "compact", "full", "auto"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := strings.Split(tc.oldText, "\n")
			b := strings.Split(tc.newText, "\n")

			refOps := referenceMyersLineDiff(a, b)
			gotOps := myersLineDiff(a, b)
			if len(gotOps) != len(refOps) {
				t.Fatalf("ops len mismatch: got %d, want %d", len(gotOps), len(refOps))
			}
			for i := range refOps {
				if gotOps[i] != refOps[i] {
					t.Fatalf("op[%d] mismatch: got %+v, want %+v", i, gotOps[i], refOps[i])
				}
			}

			refAdded, refRemoved := referenceDiffStats(tc.oldText, tc.newText)
			gotAdded, gotRemoved := diffStats(tc.oldText, tc.newText)
			if gotAdded != refAdded || gotRemoved != refRemoved {
				t.Fatalf("diffStats mismatch: got (+%d/-%d), want (+%d/-%d)", gotAdded, gotRemoved, refAdded, refRemoved)
			}

			res25 := myersLineDiffWithLimit(a, b, myersEarlyAbortProbeD)
			if res25.added != refAdded || res25.removed != refRemoved {
				t.Fatalf("maxTraceD=25 counts mismatch: got (+%d/-%d), want (+%d/-%d)", res25.added, res25.removed, refAdded, refRemoved)
			}

			for _, mode := range modes {
				sb := &sandbox{diffMode: mode}
				refBytes := 0
				got := sb.formatDiffBytesWithCache("", "boundary.txt", []byte(tc.oldText), []byte(tc.newText), false)
				want := referenceFormatDiff(mode, &refBytes, "boundary.txt", tc.oldText, tc.newText)
				if got != want {
					t.Fatalf("mode=%s mismatch:\ngot:\n%s\nwant:\n%s", mode, got, want)
				}
			}
		})
	}

	// Verify compact/full byte diffs with maxDiffLines < D <= myersHardCapD preserve exact hunk headers and omitted counts.
	t.Run("compact_full_medium_d200_preserves_exact_hunks", func(t *testing.T) {
		medOld, medNew := makeMediumEditPair(400, 100)
		medOldBytes := []byte(medOld)
		medNewBytes := []byte(medNew)
		for _, tc := range []struct {
			mode         string
			maxDiffLines int
		}{
			{"compact", 20},
			{"full", 60},
		} {
			refBytes := 0
			want := referenceFormatDiff(tc.mode, &refBytes, "med.txt", medOld, medNew)
			sb := &sandbox{diffMode: tc.mode}
			got := sb.formatDiffBytesWithCache("", "med.txt", medOldBytes, medNewBytes, false)
			if got != want {
				t.Fatalf("formatDiffBytesWithCache(%s, %d) mismatch:\ngot:\n%s\nwant:\n%s", tc.mode, tc.maxDiffLines, got, want)
			}
		}
	})
}

func TestMyersPoolConcurrencyAndDirtyV(t *testing.T) {
	smallOld, smallNew := makeSmallFarApartPair(200)
	medOld, medNew := makeMediumEditPair(400, 100)
	rewriteOld, rewriteNew := makeRewritePair(1600)

	exactCapOld := makeNumberedLines(800, "base")
	exactCapNew := append([]string(nil), exactCapOld...)
	for i := range 750 {
		exactCapNew[i] = fmt.Sprintf("rep %04d", i)
	}
	overCapOld := makeNumberedLines(800, "base")
	overCapNew := append([]string(nil), overCapOld...)
	for i := range 751 {
		overCapNew[i] = fmt.Sprintf("rep %04d", i)
	}

	type sample struct {
		name        string
		oldText     string
		newText     string
		oldBytes    []byte
		newBytes    []byte
		a           []string
		b           []string
		wantOps     []diffOp
		wantAdded   int
		wantRemoved int
		wantCompact string
		wantAuto    string
	}

	raw := []struct {
		name    string
		oldText string
		newText string
	}{
		{"small", smallOld, smallNew},
		{"medium_d200", medOld, medNew},
		{"exact_cap_1500", strings.Join(exactCapOld, "\n"), strings.Join(exactCapNew, "\n")},
		{"over_cap_1502", strings.Join(overCapOld, "\n"), strings.Join(overCapNew, "\n")},
		{"rewrite_1600", rewriteOld, rewriteNew},
	}

	samples := make([]sample, len(raw))
	for i, r := range raw {
		a := strings.Split(r.oldText, "\n")
		b := strings.Split(r.newText, "\n")
		added, removed := referenceDiffStats(r.oldText, r.newText)
		refBytesCompact := 0
		refBytesAuto := 0
		samples[i] = sample{
			name:        r.name,
			oldText:     r.oldText,
			newText:     r.newText,
			oldBytes:    []byte(r.oldText),
			newBytes:    []byte(r.newText),
			a:           a,
			b:           b,
			wantOps:     referenceMyersLineDiff(a, b),
			wantAdded:   added,
			wantRemoved: removed,
			wantCompact: referenceFormatDiff("compact", &refBytesCompact, "c.txt", r.oldText, r.newText),
			wantAuto:    referenceFormatDiff("auto", &refBytesAuto, "c.txt", r.oldText, r.newText),
		}
	}

	const workers = 12
	const iters = 20
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for it := range iters {
				s := samples[(workerID+it)%len(samples)]
				gotOps := myersLineDiff(s.a, s.b)
				if len(gotOps) != len(s.wantOps) {
					errCh <- fmt.Errorf("%s: ops len got %d, want %d", s.name, len(gotOps), len(s.wantOps))
					return
				}
				for i := range s.wantOps {
					if gotOps[i] != s.wantOps[i] {
						errCh <- fmt.Errorf("%s: op[%d] got %+v, want %+v", s.name, i, gotOps[i], s.wantOps[i])
						return
					}
				}
				gotA, gotR := diffStats(s.oldText, s.newText)
				if gotA != s.wantAdded || gotR != s.wantRemoved {
					errCh <- fmt.Errorf("%s: stats got (+%d/-%d), want (+%d/-%d)", s.name, gotA, gotR, s.wantAdded, s.wantRemoved)
					return
				}
				sbCompact := &sandbox{diffMode: "compact"}
				if gotC := sbCompact.formatDiffBytesWithCache("", "c.txt", s.oldBytes, s.newBytes, false); gotC != s.wantCompact {
					errCh <- fmt.Errorf("%s: compact diff mismatch", s.name)
					return
				}
				sb := &sandbox{diffMode: "auto"}
				if gotAuto := sb.formatDiffBytesWithCache("", "c.txt", s.oldBytes, s.newBytes, false); gotAuto != s.wantAuto {
					errCh <- fmt.Errorf("%s: auto diff mismatch", s.name)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestAutoDiffBudgetBoundaries(t *testing.T) {
	// 1. Line-count boundary: 25 changed lines (compact) vs 26 changed lines (stat).
	base := makeNumberedLines(60, "line")
	plus25 := append([]string(nil), base...)
	for i := range 25 {
		plus25 = append(plus25, fmt.Sprintf("added %d", i))
	}
	plus26 := append(append([]string(nil), plus25...), "added 25")

	baseBytes := []byte(strings.Join(base, "\n"))
	sb25 := &sandbox{diffMode: "auto"}
	d25 := sb25.formatDiffBytesWithCache("", "a.txt", baseBytes, []byte(strings.Join(plus25, "\n")), false)
	if !strings.HasPrefix(d25, "--- a/a.txt\n") {
		t.Fatalf("expected compact diff at 25 changed lines, got: %q", d25)
	}

	sb26 := &sandbox{diffMode: "auto"}
	d26 := sb26.formatDiffBytesWithCache("", "a.txt", baseBytes, []byte(strings.Join(plus26, "\n")), false)
	if d26 != "a.txt (+26/-0 lines)" {
		t.Fatalf("expected stat diff at 26 changed lines, got: %q", d26)
	}

	// 2. Pre-check byte budget boundary: diffBytes=2599 (compact) vs diffBytes=2600 (stat).
	oldSmall := []byte("alpha\nbeta\ngamma")
	newSmall := []byte("alpha\nBETA\ngamma")
	compactSample := (&sandbox{diffMode: "compact"}).formatDiffBytesWithCache("", "b.txt", oldSmall, newSmall, false)

	sb2599 := &sandbox{diffMode: "auto", diffBytes: 2599}
	d2599 := sb2599.formatDiffBytesWithCache("", "b.txt", oldSmall, newSmall, false)
	if d2599 != compactSample {
		t.Fatalf("expected compact diff at diffBytes=2599, got: %q", d2599)
	}
	if sb2599.diffBytes != 2599+len(compactSample) {
		t.Fatalf("expected diffBytes=%d, got %d", 2599+len(compactSample), sb2599.diffBytes)
	}

	sb2600 := &sandbox{diffMode: "auto", diffBytes: 2600}
	d2600 := sb2600.formatDiffBytesWithCache("", "b.txt", oldSmall, newSmall, false)
	if d2600 != "b.txt (+1/-1 lines)" {
		t.Fatalf("expected stat diff at diffBytes=2600, got: %q", d2600)
	}

	// 3. Total byte budget boundary: diffBytes+len(d) == 3200 (compact) vs 3201 (stat).
	// Make a single changed line whose compact diff is > 700 bytes so we can test around 3200
	// while keeping starting diffBytes < 2600.
	longOld := []byte("prefix\n" + strings.Repeat("a", 400) + "\nsuffix")
	longNew := []byte("prefix\n" + strings.Repeat("b", 400) + "\nsuffix")
	longCompact := (&sandbox{diffMode: "compact"}).formatDiffBytesWithCache("", "c.txt", longOld, longNew, false)
	startExact := 3200 - len(longCompact)
	if startExact >= 2600 || startExact < 0 {
		t.Fatalf("unexpected compact diff len %d for boundary test", len(longCompact))
	}

	sbExact := &sandbox{diffMode: "auto", diffBytes: startExact}
	dExact := sbExact.formatDiffBytesWithCache("", "c.txt", longOld, longNew, false)
	if dExact != longCompact || sbExact.diffBytes != 3200 {
		t.Fatalf("expected compact diff at exact 3200 boundary, got len=%d diffBytes=%d", len(dExact), sbExact.diffBytes)
	}

	sbOver := &sandbox{diffMode: "auto", diffBytes: startExact + 1}
	dOver := sbOver.formatDiffBytesWithCache("", "c.txt", longOld, longNew, false)
	wantStat := "c.txt (+1/-1 lines)"
	if dOver != wantStat || sbOver.diffBytes != startExact+1+len(wantStat) {
		t.Fatalf("expected stat diff at 3201 boundary, got %q diffBytes=%d", dOver, sbOver.diffBytes)
	}
}

func TestNetDiffCacheHitInvalidationAndBudgetReset(t *testing.T) {
	// 1. Single edit via fs.edit and fs.editLines populates cache and matches reference across modes.
	for _, mode := range []string{"none", "stat", "compact", "full", "auto"} {
		t.Run("single_edit_"+mode, func(t *testing.T) {
			dir := t.TempDir()
			p1 := filepath.Join(dir, "one.txt")
			p2 := filepath.Join(dir, "two.txt")
			orig1 := "l1\nl2\nl3\nl4\nl5\n"
			orig2 := "a1\na2\na3\na4\na5\n"
			mustWriteFile(t, p1, orig1)
			mustWriteFile(t, p2, orig2)

			res := runCodeExec(ExecRequest{
				Cwd:      dir,
				DiffMode: mode,
				Code: `
					fs.edit("one.txt", "l3", "L3_EDITED");
					fs.editLines("two.txt", 2, 2, "A2_EDITED");
				`,
			})
			if res.Error != "" {
				t.Fatalf("runCodeExec error: %s", res.Error)
			}

			refBytes := 0
			var wantDiffs []string
			if d := referenceFormatDiff(mode, &refBytes, "one.txt", orig1, "l1\nl2\nL3_EDITED\nl4\nl5\n"); d != "" {
				wantDiffs = append(wantDiffs, d)
			}
			if d := referenceFormatDiff(mode, &refBytes, "two.txt", orig2, "a1\nA2_EDITED\na3\na4\na5\n"); d != "" {
				wantDiffs = append(wantDiffs, d)
			}
			if len(res.Diffs) != len(wantDiffs) {
				t.Fatalf("mode=%s diffs len: got %d, want %d (%#v vs %#v)", mode, len(res.Diffs), len(wantDiffs), res.Diffs, wantDiffs)
			}
			for i := range wantDiffs {
				if res.Diffs[i] != wantDiffs[i] {
					t.Fatalf("mode=%s diff[%d] mismatch:\ngot:\n%s\nwant:\n%s", mode, i, res.Diffs[i], wantDiffs[i])
				}
			}
		})
	}

	// 2. Multi-edit on the same file must invalidate cache and compute true net diff against original.
	t.Run("multi_edit_same_file", func(t *testing.T) {
		dir := t.TempDir()
		orig := "line1\nline2\nline3\nline4\n"
		mustWriteFile(t, filepath.Join(dir, "multi.txt"), orig)
		res := runCodeExec(ExecRequest{
			Cwd:      dir,
			DiffMode: "auto",
			Code: `
				fs.edit("multi.txt", "line2", "LINE2_V1");
				fs.edit("multi.txt", "LINE2_V1", "LINE2_V2");
				fs.editLines("multi.txt", 4, 4, "LINE4_FINAL");
			`,
		})
		if res.Error != "" {
			t.Fatalf("runCodeExec error: %s", res.Error)
		}
		final := "line1\nLINE2_V2\nline3\nLINE4_FINAL\n"
		want := (&sandbox{diffMode: "compact"}).formatDiffBytesWithCache("", "multi.txt", []byte(orig), []byte(final), false)
		if len(res.Diffs) != 1 || res.Diffs[0] != want {
			t.Fatalf("multi-edit net diff mismatch:\ngot:\n%#v\nwant:\n%s", res.Diffs, want)
		}
	})

	// 3. External shell modification after non-atomic fs.edit must miss cache on bytes.Equal.
	t.Run("external_shell_write_invalidates_cache", func(t *testing.T) {
		dir := t.TempDir()
		orig := "alpha\nbeta\ngamma\n"
		mustWriteFile(t, filepath.Join(dir, "ext.txt"), orig)
		atomicFalse := false
		allowShellTrue := true
		res := runCodeExec(ExecRequest{
			Cwd:        dir,
			DiffMode:   "auto",
			Atomic:     &atomicFalse,
			AllowShell: &allowShellTrue,
			Code: `
				fs.edit("ext.txt", "beta", "BETA_FROM_EDIT");
				sh.run("printf 'alpha\\nBETA_FROM_SHELL\\ngamma\\n' > ext.txt");
			`,
		})
		if res.Error != "" {
			t.Fatalf("runCodeExec error: %s", res.Error)
		}
		final := "alpha\nBETA_FROM_SHELL\ngamma\n"
		want := (&sandbox{diffMode: "compact"}).formatDiffBytesWithCache("", "ext.txt", []byte(orig), []byte(final), false)
		if len(res.Diffs) != 1 || res.Diffs[0] != want {
			t.Fatalf("shell-modified net diff mismatch:\ngot:\n%#v\nwant:\n%s", res.Diffs, want)
		}
	})

	// 4. fs.edit produced stat because diffBytes >= 2600, then computeNetDiffs resets diffBytes=0
	// and must compute the compact diff when added+removed <= 25.
	t.Run("budget_reset_upgrades_stat_to_compact", func(t *testing.T) {
		dir := t.TempDir()
		abs := filepath.Join(dir, "small.txt")
		orig := "one\ntwo\nthree\n"
		updated := "one\nTWO\nthree\n"
		mustWriteFile(t, abs, orig)
		sb := &sandbox{
			root:            dir,
			realRoot:        dir,
			diffMode:        "auto",
			diffBytes:       2600, // already at budget ceiling during fs.edit
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
		}
		if err := sb.stageWrite(abs, "small.txt", []byte(updated)); err != nil {
			t.Fatal(err)
		}
		editDiff := sb.formatDiffForEditBytes(abs, "small.txt", []byte(orig), []byte(updated))
		if editDiff != "small.txt (+1/-1 lines)" {
			t.Fatalf("expected stat diff during fs.edit at diffBytes=2600, got %q", editDiff)
		}
		// Cache should hold counts only (hasCompact == false).
		entry, ok := sb.netDiffCache[abs]
		if !ok || !entry.hasCounts || entry.hasCompact {
			t.Fatalf("unexpected cache entry: %+v (ok=%v)", entry, ok)
		}

		// computeNetDiffs resets diffBytes=0, so it must emit the compact diff.
		_, diffs := sb.computeNetDiffs(false)
		wantCompact := (&sandbox{diffMode: "compact"}).formatDiffBytesWithCache("", "small.txt", []byte(orig), []byte(updated), false)
		if len(diffs) != 1 || diffs[0] != wantCompact {
			t.Fatalf("expected computeNetDiffs to upgrade stat to compact:\ngot:\n%#v\nwant:\n%s", diffs, wantCompact)
		}
	})

	// 5. revertAll resets netDiffCache.
	t.Run("revertAll_clears_cache", func(t *testing.T) {
		dir := t.TempDir()
		abs := filepath.Join(dir, "rev.txt")
		mustWriteFile(t, abs, "a\n")
		sb := &sandbox{
			root:            dir,
			realRoot:        dir,
			diffMode:        "auto",
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
		}
		if err := sb.stageWrite(abs, "rev.txt", []byte("b\n")); err != nil {
			t.Fatal(err)
		}
		sb.formatDiffForEditBytes(abs, "rev.txt", []byte("a\n"), []byte("b\n"))
		if len(sb.netDiffCache) != 1 {
			t.Fatalf("expected 1 cached entry, got %d", len(sb.netDiffCache))
		}
		if _, err := sb.revertAll(); err != nil {
			t.Fatal(err)
		}
		if len(sb.netDiffCache) != 0 {
			t.Fatalf("expected netDiffCache empty after revertAll, got %d", len(sb.netDiffCache))
		}
	})

	// 6. 20-file diff cap preserved in computeNetDiffs.
	t.Run("twenty_file_cap", func(t *testing.T) {
		dir := t.TempDir()
		var js strings.Builder
		for i := range 22 {
			name := fmt.Sprintf("f%02d.txt", i)
			mustWriteFile(t, filepath.Join(dir, name), "old\n")
			fmt.Fprintf(&js, "fs.edit(%q, 'old', 'new');\n", name)
		}
		res := runCodeExec(ExecRequest{
			Cwd:      dir,
			DiffMode: "stat",
			Code:     js.String(),
		})
		if res.Error != "" {
			t.Fatalf("runCodeExec error: %s", res.Error)
		}
		if len(res.EditedFiles) != 22 {
			t.Fatalf("expected 22 edited files, got %d", len(res.EditedFiles))
		}
		if len(res.Diffs) != 21 || res.Diffs[20] != "... (+2 more edited files omitted from diffs)" {
			t.Fatalf("expected 20 diffs + omitted summary, got len=%d last=%q", len(res.Diffs), res.Diffs[len(res.Diffs)-1])
		}
	})
}

func TestFormatDiffAutoLargeRewriteAllocs(t *testing.T) {
	oldText, newText := makeRewritePair(2000)
	oldBytes := []byte(oldText)
	newBytes := []byte(newText)

	allocs := testing.AllocsPerRun(5, func() {
		sb := &sandbox{diffMode: "auto"}
		out := sb.formatDiffBytesWithCache("", "rewrite.txt", oldBytes, newBytes, false)
		if out != "rewrite.txt (+2000/-2000 lines)" {
			t.Fatalf("unexpected output: %q", out)
		}
	})
	// Before optimization, cap-hitting auto diff allocated >3,000 objects (~70.96 MiB).
	// With compact triangular trace (maxTraceD=25) and single-pass auto, it should allocate ~15 objects.
	const maxAllowedAllocs = 50
	if allocs > maxAllowedAllocs {
		t.Fatalf("formatDiffBytesWithCache(auto) on 2000-line rewrite allocated %.0f times/op (limit %d); trace cloning or redundant Myers pass regressed", allocs, maxAllowedAllocs)
	}
}

func TestFormatDiffAndFormatDiffForEditParity(t *testing.T) {
	modes := []string{"none", "stat", "compact", "full", "auto"}

	longOld := "prefix\n" + strings.Repeat("a", 400) + "\nsuffix\n"
	longNew := "prefix\n" + strings.Repeat("b", 400) + "\nsuffix\n"

	largeBase := makeNumberedLines(40, "line")
	largeEdited := append([]string(nil), largeBase...)
	for i := range 30 {
		largeEdited = append(largeEdited, fmt.Sprintf("extra %d", i))
	}

	cases := []struct {
		name           string
		oldText        string
		newText        string
		startDiffBytes int
		expectCache    bool // for auto mode with canCache=true
		expectCompact  bool // for auto mode with canCache=true
	}{
		{
			name:        "identical",
			oldText:     "alpha\nbeta\ngamma\n",
			newText:     "alpha\nbeta\ngamma\n",
			expectCache: false,
		},
		{
			name:          "small_edit_within_budget",
			oldText:       "alpha\nbeta\ngamma\n",
			newText:       "alpha\nBETA\ngamma\n",
			expectCache:   true,
			expectCompact: true,
		},
		{
			name:           "small_edit_exceeds_3200_budget",
			oldText:        longOld,
			newText:        longNew,
			startDiffBytes: 2500,
			expectCache:    true,
			expectCompact:  true,
		},
		{
			name:           "at_2600_budget_ceiling",
			oldText:        "alpha\nbeta\ngamma\n",
			newText:        "alpha\nBETA\ngamma\n",
			startDiffBytes: 2600,
			expectCache:    true,
			expectCompact:  false,
		},
		{
			name:          "large_edit_over_25_lines",
			oldText:       strings.Join(largeBase, "\n"),
			newText:       strings.Join(largeEdited, "\n"),
			expectCache:   true,
			expectCompact: false,
		},
	}

	for _, tc := range cases {
		for _, mode := range modes {
			t.Run(tc.name+"_"+mode, func(t *testing.T) {
				const abs = "/tmp/parity.txt"
				const rel = "parity.txt"
				oldBytes := []byte(tc.oldText)
				newBytes := []byte(tc.newText)

				sbPlain := &sandbox{
					diffMode:  mode,
					diffBytes: tc.startDiffBytes,
				}
				gotPlain := sbPlain.formatDiffBytesWithCache("", rel, oldBytes, newBytes, false)

				sbUncached := &sandbox{
					diffMode:  mode,
					diffBytes: tc.startDiffBytes,
				}
				gotUncached := sbUncached.formatDiffForEditBytes(abs, rel, oldBytes, newBytes)

				sbCached := &sandbox{
					diffMode:  mode,
					diffBytes: tc.startDiffBytes,
					originals: map[string]origFileSnap{
						abs: {existed: true, data: append([]byte(nil), oldBytes...)},
					},
				}
				gotCached := sbCached.formatDiffForEditBytes(abs, rel, oldBytes, newBytes)

				if gotUncached != gotPlain {
					t.Fatalf("mode=%s uncached output mismatch:\ngot:\n%q\nwant:\n%q", mode, gotUncached, gotPlain)
				}
				if gotCached != gotPlain {
					t.Fatalf("mode=%s cached output mismatch:\ngot:\n%q\nwant:\n%q", mode, gotCached, gotPlain)
				}
				if sbUncached.diffBytes != sbPlain.diffBytes {
					t.Fatalf("mode=%s uncached diffBytes mismatch: got %d, want %d", mode, sbUncached.diffBytes, sbPlain.diffBytes)
				}
				if sbCached.diffBytes != sbPlain.diffBytes {
					t.Fatalf("mode=%s cached diffBytes mismatch: got %d, want %d", mode, sbCached.diffBytes, sbPlain.diffBytes)
				}
				if len(sbUncached.netDiffCache) != 0 {
					t.Fatalf("mode=%s expected no cache entry when originals missing, got %d", mode, len(sbUncached.netDiffCache))
				}

				if mode == "auto" {
					entry, ok := sbCached.netDiffCache[abs]
					if ok != tc.expectCache {
						t.Fatalf("mode=auto cache presence mismatch: got ok=%v, want %v", ok, tc.expectCache)
					}
					if ok && entry.hasCompact != tc.expectCompact {
						t.Fatalf("mode=auto cache hasCompact mismatch: got %v, want %v", entry.hasCompact, tc.expectCompact)
					}
				}
			})
		}
	}
}

func BenchmarkMyers_SmallEditFarApart_2000Lines(b *testing.B) {
	oldText, newText := makeSmallFarApartPair(2000)
	a := strings.Split(oldText, "\n")
	c := strings.Split(newText, "\n")
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		ops := myersLineDiff(a, c)
		if len(ops) == 0 {
			b.Fatal("empty ops")
		}
	}
}

func BenchmarkMyers_MediumEdit_D200_2000Lines(b *testing.B) {
	oldText, newText := makeMediumEditPair(2000, 100)
	a := strings.Split(oldText, "\n")
	c := strings.Split(newText, "\n")
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		ops := myersLineDiff(a, c)
		if len(ops) == 0 {
			b.Fatal("empty ops")
		}
	}
}

func BenchmarkMyers_LargeRewrite_HitCapD1500(b *testing.B) {
	oldText, newText := makeRewritePair(2000)
	a := strings.Split(oldText, "\n")
	c := strings.Split(newText, "\n")
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		ops := myersLineDiff(a, c)
		if len(ops) == 0 {
			b.Fatal("empty ops")
		}
	}
}

func BenchmarkFormatDiff_Auto_SmallEdit(b *testing.B) {
	oldText, newText := makeSmallFarApartPair(2000)
	oldBytes := []byte(oldText)
	newBytes := []byte(newText)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		sb := &sandbox{diffMode: "auto"}
		if d := sb.formatDiffBytesWithCache("", "app.go", oldBytes, newBytes, false); d == "" {
			b.Fatal("empty diff")
		}
	}
}

func BenchmarkFormatDiff_Auto_BudgetOverflow(b *testing.B) {
	// Small edit (D <= 25) whose compact diff pushes diffBytes over 3200,
	// previously triggering 3 redundant Myers runs.
	oldLines := makeNumberedLines(2000, "same")
	newLines := append([]string(nil), oldLines...)
	newLines[10] = strings.Repeat("X", 800)
	oldBytes := []byte(strings.Join(oldLines, "\n"))
	newBytes := []byte(strings.Join(newLines, "\n"))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		sb := &sandbox{diffMode: "auto", diffBytes: 2500}
		if d := sb.formatDiffBytesWithCache("", "app.go", oldBytes, newBytes, false); d == "" {
			b.Fatal("empty diff")
		}
	}
}

func BenchmarkFormatDiff_Auto_LargeRewrite(b *testing.B) {
	oldText, newText := makeRewritePair(2000)
	oldBytes := []byte(oldText)
	newBytes := []byte(newText)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		sb := &sandbox{diffMode: "auto"}
		if d := sb.formatDiffBytesWithCache("", "app.go", oldBytes, newBytes, false); d == "" {
			b.Fatal("empty diff")
		}
	}
}

func BenchmarkRunCodeExec_FsEdit_LargeRewrite(b *testing.B) {
	oldText, newText := makeRewritePair(2000)
	dir := b.TempDir()
	target := filepath.Join(dir, "big.txt")
	mustWriteFile(b, target, oldText)
	// Stage replacement in a sibling file so JS code stays small and does not dominate parsing.
	repFile := filepath.Join(dir, "replacement.txt")
	mustWriteFile(b, repFile, newText)
	code := `
		const oldText = fs.read("big.txt");
		const newText = fs.read("replacement.txt");
		fs.edit("big.txt", oldText, newText);
	`
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res := runCodeExec(ExecRequest{
			Cwd:      dir,
			DryRun:   true,
			DiffMode: "auto",
			Code:     code,
		})
		if res.Error != "" {
			b.Fatalf("runCodeExec error: %s", res.Error)
		}
	}
}

func TestFsEditAndEditLinesLazyDiffProperty(t *testing.T) {
	modes := []string{"auto", "stat", "compact", "full", "none"}
	orig1 := "alpha\nbeta\ngamma\ndelta\n"
	orig2 := "one\ntwo\nthree\nfour\n"

	for _, mode := range modes {
		t.Run("mode_"+mode, func(t *testing.T) {
			dir := t.TempDir()
			mustWriteFile(t, filepath.Join(dir, "a.txt"), orig1)
			mustWriteFile(t, filepath.Join(dir, "b.txt"), orig2)
			allowShell := false
			res := runCodeExec(ExecRequest{
				Cwd:        dir,
				DiffMode:   mode,
				AllowShell: &allowShell,
				Code: `
					const r1 = fs.edit("a.txt", "beta", "BETA");
					const r2 = fs.editLines("b.txt", 3, 3, "THREE");
					const d1a = r1.diff;
					const d1b = r1.diff;
					const d2a = r2.diff;
					const d2b = r2.diff;
					console.log(JSON.stringify({
						r1HasDiff: "diff" in r1,
						r2HasDiff: "diff" in r2,
						r1KeysHasDiff: Object.keys(r1).includes("diff"),
						r2KeysHasDiff: Object.keys(r2).includes("diff"),
						r1Same: d1a === d1b,
						r2Same: d2a === d2b,
						r1Diff: d1a === undefined ? null : d1a,
						r2Diff: d2a === undefined ? null : d2a,
						r1Json: JSON.parse(JSON.stringify(r1)),
						r2Json: JSON.parse(JSON.stringify(r2)),
					}));
				`,
			})
			if res.Error != "" {
				t.Fatalf("mode=%s runCodeExec error: %s", mode, res.Error)
			}

			var got struct {
				R1HasDiff     bool           `json:"r1HasDiff"`
				R2HasDiff     bool           `json:"r2HasDiff"`
				R1KeysHasDiff bool           `json:"r1KeysHasDiff"`
				R2KeysHasDiff bool           `json:"r2KeysHasDiff"`
				R1Same        bool           `json:"r1Same"`
				R2Same        bool           `json:"r2Same"`
				R1Diff        *string        `json:"r1Diff"`
				R2Diff        *string        `json:"r2Diff"`
				R1Json        map[string]any `json:"r1Json"`
				R2Json        map[string]any `json:"r2Json"`
			}
			if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &got); err != nil {
				t.Fatalf("mode=%s decode stdout %q: %v", mode, res.Stdout, err)
			}
			if !got.R1Same || !got.R2Same {
				t.Fatalf("mode=%s expected repeated reads of res.diff to be memoized/identical", mode)
			}

			if mode == "none" {
				if got.R1HasDiff || got.R2HasDiff || got.R1KeysHasDiff || got.R2KeysHasDiff {
					t.Fatalf("mode=none expected diff property omitted, got %+v", got)
				}
				if got.R1Diff != nil || got.R2Diff != nil {
					t.Fatalf("mode=none expected undefined diff, got r1=%v r2=%v", got.R1Diff, got.R2Diff)
				}
				if _, ok := got.R1Json["diff"]; ok {
					t.Fatalf("mode=none expected JSON.stringify(r1) to omit diff, got %v", got.R1Json)
				}
				if _, ok := got.R2Json["diff"]; ok {
					t.Fatalf("mode=none expected JSON.stringify(r2) to omit diff, got %v", got.R2Json)
				}
				return
			}

			if !got.R1HasDiff || !got.R2HasDiff || !got.R1KeysHasDiff || !got.R2KeysHasDiff {
				t.Fatalf("mode=%s expected enumerable diff property, got %+v", mode, got)
			}
			refBytes := 0
			want1 := referenceFormatDiff(mode, &refBytes, "a.txt", orig1, "alpha\nBETA\ngamma\ndelta\n")
			want2 := referenceFormatDiff(mode, &refBytes, "b.txt", orig2, "one\ntwo\nTHREE\nfour\n")
			if got.R1Diff == nil || *got.R1Diff != want1 {
				t.Fatalf("mode=%s fs.edit res.diff mismatch:\ngot:\n%v\nwant:\n%s", mode, got.R1Diff, want1)
			}
			if got.R2Diff == nil || *got.R2Diff != want2 {
				t.Fatalf("mode=%s fs.editLines res.diff mismatch:\ngot:\n%v\nwant:\n%s", mode, got.R2Diff, want2)
			}
			if got.R1Json["diff"] != want1 || got.R2Json["diff"] != want2 {
				t.Fatalf("mode=%s JSON.stringify diff mismatch: r1=%v r2=%v", mode, got.R1Json["diff"], got.R2Json["diff"])
			}
		})
	}
}

func TestFormatDiffBytesWithCacheParity(t *testing.T) {
	baseLines := makeNumberedLines(40, "line")
	editStart := append([]string(nil), baseLines...)
	editStart[0] = "CHANGED_FIRST"

	editMid := append([]string(nil), baseLines...)
	editMid[20] = "CHANGED_MID"

	editEnd := append([]string(nil), baseLines...)
	editEnd[len(editEnd)-1] = "CHANGED_LAST"

	editMulti := append([]string(nil), baseLines...)
	editMulti[2] = "CHANGED_2"
	editMulti[37] = "CHANGED_37"

	cases := []struct {
		name string
		old  string
		new  string
	}{
		{"identical", strings.Join(baseLines, "\n") + "\n", strings.Join(baseLines, "\n") + "\n"},
		{"start_of_file", strings.Join(baseLines, "\n") + "\n", strings.Join(editStart, "\n") + "\n"},
		{"mid_of_file", strings.Join(baseLines, "\n") + "\n", strings.Join(editMid, "\n") + "\n"},
		{"end_of_file", strings.Join(baseLines, "\n") + "\n", strings.Join(editEnd, "\n") + "\n"},
		{"multi_hunk", strings.Join(baseLines, "\n") + "\n", strings.Join(editMulti, "\n") + "\n"},
		{"no_trailing_nl_added", "a\nb\nc", "a\nb\nc\n"},
		{"trailing_nl_removed", "a\nb\nc\n", "a\nb\nc"},
		{"single_line", "hello", "world"},
		{"empty_to_nonempty", "", "first\nsecond\n"},
		{"nonempty_to_empty", "first\nsecond\n", ""},
	}

	for _, mode := range []string{"none", "stat", "compact", "full", "auto"} {
		for _, tc := range cases {
			sbBytes := &sandbox{diffMode: mode}
			refBytes := 0
			want := referenceFormatDiff(mode, &refBytes, "sample.go", tc.old, tc.new)
			got := sbBytes.formatDiffBytesWithCache("", "sample.go", []byte(tc.old), []byte(tc.new), false)
			if got != want {
				t.Fatalf("mode=%s case=%s mismatch:\ngot:\n%s\nwant:\n%s", mode, tc.name, got, want)
			}
			if sbBytes.diffBytes != refBytes {
				t.Fatalf("mode=%s case=%s diffBytes mismatch: got %d, want %d", mode, tc.name, sbBytes.diffBytes, refBytes)
			}
		}
	}
}

func referenceTrimCommonLineWindowBytes(orig, cur []byte, ctxLines int) (origWin, curWin []byte, baseLine int) {
	if bytes.Equal(orig, cur) {
		return nil, nil, 1
	}
	minLen := min(len(orig), len(cur))
	diffStart := 0
	for diffStart < minLen && orig[diffStart] == cur[diffStart] {
		diffStart++
	}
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
		origSep := origCut + sepOffset
		curSep := curCut + sepOffset
		if origSep >= winStart && curSep >= winStart {
			pos := origSep
			kept := 0
			for kept < ctxLines {
				nextNL := bytes.IndexByte(orig[pos+1:], '\n')
				if nextNL < 0 {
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

func TestTrimCommonLineWindowBytesBoundaries(t *testing.T) {
	makeLinesOfByteLen := func(targetBytes int) []byte {
		var buf bytes.Buffer
		lineNum := 0
		for buf.Len() < targetBytes {
			fmt.Fprintf(&buf, "line-%05d-payload\n", lineNum)
			lineNum++
		}
		return buf.Bytes()[:targetBytes]
	}

	flipByteAt := func(src []byte, idx int) []byte {
		dst := append([]byte(nil), src...)
		if dst[idx] == 'X' {
			dst[idx] = 'Y'
		} else {
			dst[idx] = 'X'
		}
		return dst
	}

	type testCase struct {
		name string
		orig []byte
		cur  []byte
	}

	chunk := trimCommonChunkSize
	cases := []testCase{
		{"identical_nil", nil, nil},
		{"identical_empty", []byte{}, []byte{}},
		{"identical_short", []byte("abc\ndef\n"), []byte("abc\ndef\n")},
		{"identical_chunk_minus_1", makeLinesOfByteLen(chunk - 1), makeLinesOfByteLen(chunk - 1)},
		{"identical_exact_chunk", makeLinesOfByteLen(chunk), makeLinesOfByteLen(chunk)},
		{"identical_chunk_plus_1", makeLinesOfByteLen(chunk + 1), makeLinesOfByteLen(chunk + 1)},
		{"identical_multi_chunk", makeLinesOfByteLen(chunk*4 + 17), makeLinesOfByteLen(chunk*4 + 17)},
		{"empty_to_short", nil, []byte("a")},
		{"short_to_empty", []byte("a"), nil},
		{"short_single_byte_diff", []byte("a"), []byte("b")},
		{"short_prefix_extension", []byte("abc"), []byte("abcd")},
		{"short_prefix_shrink", []byte("abcd"), []byte("abc")},
		{"overlapping_prefix_suffix_insert", []byte("aaaa"), []byte("aaaaa")},
		{"overlapping_prefix_suffix_delete", []byte("aaaaa"), []byte("aaaa")},
		{"overlapping_lines_insert", []byte("dup\ndup\ndup\n"), []byte("dup\ndup\ndup\ndup\n")},
		{"overlapping_lines_delete", []byte("dup\ndup\ndup\ndup\n"), []byte("dup\ndup\ndup\n")},
		{"missing_trailing_nl_add", []byte("a\nb\nc"), []byte("a\nb\nc\n")},
		{"missing_trailing_nl_del", []byte("a\nb\nc\n"), []byte("a\nb\nc")},
	}

	// Prefix/suffix chunk boundary mutations across 3 chunks of structured lines.
	large := makeLinesOfByteLen(chunk*3 + 37)
	boundaryOffsets := []int{
		0,
		1,
		chunk - 1,
		chunk,
		chunk + 1,
		chunk*2 - 1,
		chunk * 2,
		chunk*2 + 1,
		len(large) - chunk - 1,
		len(large) - chunk,
		len(large) - chunk + 1,
		len(large) - 2,
		len(large) - 1,
	}
	for _, off := range boundaryOffsets {
		if off < 0 || off >= len(large) {
			continue
		}
		cases = append(cases, testCase{
			name: fmt.Sprintf("flip_at_%d", off),
			orig: large,
			cur:  flipByteAt(large, off),
		})
	}

	// Insert/delete in the middle with exact chunk-sized common prefix and suffix.
	midPfx := makeLinesOfByteLen(chunk * 2)
	midSfx := makeLinesOfByteLen(chunk * 2)
	origMid := append(append(append([]byte(nil), midPfx...), []byte("\nOLD_MID\n")...), midSfx...)
	curMid := append(append(append([]byte(nil), midPfx...), []byte("\nNEW_MID_LONGER\n")...), midSfx...)
	cases = append(cases, testCase{name: "multi_chunk_prefix_and_suffix", orig: origMid, cur: curMid})

	for _, tc := range cases {
		for _, ctxLines := range []int{0, 1, 3} {
			gotOrig, gotCur, gotBase := trimCommonLineWindowBytes(tc.orig, tc.cur, ctxLines)
			wantOrig, wantCur, wantBase := referenceTrimCommonLineWindowBytes(tc.orig, tc.cur, ctxLines)
			if gotBase != wantBase {
				t.Fatalf("%s ctx=%d baseLine mismatch: got %d, want %d", tc.name, ctxLines, gotBase, wantBase)
			}
			if (gotOrig == nil) != (wantOrig == nil) || !bytes.Equal(gotOrig, wantOrig) {
				t.Fatalf("%s ctx=%d origWin mismatch: got %q (nil=%v), want %q (nil=%v)",
					tc.name, ctxLines, gotOrig, gotOrig == nil, wantOrig, wantOrig == nil)
			}
			if (gotCur == nil) != (wantCur == nil) || !bytes.Equal(gotCur, wantCur) {
				t.Fatalf("%s ctx=%d curWin mismatch: got %q (nil=%v), want %q (nil=%v)",
					tc.name, ctxLines, gotCur, gotCur == nil, wantCur, wantCur == nil)
			}
		}
	}
}

func TestMyersBuildResultInPlaceSingleAlloc(t *testing.T) {
	oldText, newText := makeSmallFarApartPair(2000)
	a := strings.Split(oldText, "\n")
	b := strings.Split(newText, "\n")

	// Warm up sync.Pools before measuring allocations.
	_ = myersLineDiff(a, b)

	allocs := testing.AllocsPerRun(20, func() {
		ops := myersLineDiff(a, b)
		if len(ops) != len(a)+2 {
			t.Fatalf("unexpected ops len %d, want %d", len(ops), len(a)+2)
		}
	})
	if allocs > 1 {
		t.Fatalf("myersLineDiff on 2000-line small edit allocated %.0f times/op, want <= 1 (in-place ops without midOps)", allocs)
	}
}

func TestSplitLinesPooledParity(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{name: "empty", in: ""},
		{name: "single_line", in: "hello"},
		{name: "single_newline", in: "\n"},
		{name: "trailing_newline", in: "alpha\n"},
		{name: "leading_newline", in: "\nalpha"},
		{name: "consecutive_newlines", in: "a\n\nb\n\n"},
		{name: "multi_line", in: "line1\nline2\nline3"},
		{name: "exceeds_pool_cap", in: strings.Join(makeNumberedLines(myersMaxPooledLinesCap+50, "row"), "\n")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := strings.Split(tc.in, "\n")
			buf, got := splitLinesPooled(tc.in)
			if len(got) != len(want) {
				putDiffLinesBuf(buf)
				t.Fatalf("len mismatch: got %d, want %d", len(got), len(want))
			}
			for i := range want {
				if got[i] != want[i] {
					putDiffLinesBuf(buf)
					t.Fatalf("line[%d] mismatch: got %q, want %q", i, got[i], want[i])
				}
			}
			putDiffLinesBuf(buf)
			// Verify every element was cleared before returning to pool.
			for i, s := range buf.s[:cap(buf.s)] {
				if s != "" {
					t.Fatalf("buf.s[%d] not cleared: %q", i, s)
				}
			}
		})
	}
}

func TestHasEnoughCommonLinesHashTable(t *testing.T) {
	cases := []struct {
		name      string
		a, b      []string
		minCommon int
		want      bool
	}{
		{name: "min_zero", a: []string{"a"}, b: []string{"b"}, minCommon: 0, want: true},
		{name: "min_negative", a: nil, b: nil, minCommon: -1, want: true},
		{name: "small_shorter_than_min", a: []string{"a"}, b: []string{"a", "b"}, minCommon: 2, want: false},
		{name: "exact_duplicates_pass", a: []string{"a", "a", "b"}, b: []string{"a", "a", "a"}, minCommon: 2, want: true},
		{name: "exact_duplicates_fail", a: []string{"a", "a", "b"}, b: []string{"a", "a", "a"}, minCommon: 3, want: false},
		{name: "swapped_order", a: []string{"x", "y", "z", "w"}, b: []string{"w", "x"}, minCommon: 2, want: true},
		{name: "empty_lines", a: []string{"", "", "x"}, b: []string{"", "y", ""}, minCommon: 2, want: true},
		{name: "disjoint_large_rewrite", a: makeNumberedLines(2000, "old"), b: makeNumberedLines(2000, "new"), minCommon: 1250, want: false},
		{name: "exceeds_pool_cap", a: makeNumberedLines(myersMaxPooledHashCap/2+64, "old"), b: makeNumberedLines(myersMaxPooledHashCap/2+64, "new"), minCommon: 100, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasEnoughCommonLines(tc.a, tc.b, tc.minCommon); got != tc.want {
				t.Fatalf("hasEnoughCommonLines() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFormatDiffBytesWithCacheNoAliasing(t *testing.T) {
	modes := []string{"stat", "compact", "full", "auto"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			oldOrig := "line 1\nline 2\nline 3\nline 4\nline 5\n"
			newOrig := "line 1\nLINE TWO\nline 3\nline 4\nline 5\n"
			oldBytes := []byte(oldOrig)
			newBytes := []byte(newOrig)

			sb := &sandbox{diffMode: mode}
			got := sb.formatDiffBytesWithCache("/tmp/a.txt", "a.txt", oldBytes, newBytes, true)
			wantCopy := strings.Clone(got)
			entryBefore := sb.netDiffCache["/tmp/a.txt"]
			wantCompact := strings.Clone(entryBefore.compactDiff)
			wantFull := strings.Clone(entryBefore.fullDiff)

			// Mutate both input buffers in-place; if any read-only unsafe.String view escaped,
			// the returned or cached diff strings would be corrupted.
			for i := range oldBytes {
				oldBytes[i] = 'Z'
			}
			for i := range newBytes {
				newBytes[i] = 'Q'
			}

			if got != wantCopy {
				t.Fatalf("mode=%s returned diff aliased input bytes:\ngot:\n%s\nwant:\n%s", mode, got, wantCopy)
			}
			entryAfter := sb.netDiffCache["/tmp/a.txt"]
			if entryAfter.compactDiff != wantCompact || entryAfter.fullDiff != wantFull {
				t.Fatalf("mode=%s cached diff aliased input bytes", mode)
			}
		})
	}
}

func TestFormatDiffBytesWithCacheAllocBudget(t *testing.T) {
	// Verify 2,000-line small edit avoids copying window bytes (~94 KB) and splitting (~63 KB).
	smallOld, smallNew := makeSmallFarApartPair(2000)
	smallOldBytes, smallNewBytes := []byte(smallOld), []byte(smallNew)
	smallRes := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			sb := &sandbox{diffMode: "auto"}
			if d := sb.formatDiffBytesWithCache("", "app.go", smallOldBytes, smallNewBytes, false); d == "" {
				b.Fatal("empty diff")
			}
		}
	})
	if bpo := smallRes.AllocedBytesPerOp(); bpo > 120_000 {
		t.Fatalf("formatDiffBytesWithCache(auto, 2000-line small edit) allocated %d B/op, want <= 120000 (baseline was ~215 KB/op)", bpo)
	}

	// Verify 2,000-line rewrite avoids window copies, strings.Split, and map[string]int (~274 KB/op baseline).
	rwOld, rwNew := makeRewritePair(2000)
	rwOldBytes, rwNewBytes := []byte(rwOld), []byte(rwNew)
	rwRes := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			sb := &sandbox{diffMode: "auto"}
			if d := sb.formatDiffBytesWithCache("", "app.go", rwOldBytes, rwNewBytes, false); d != "app.go (+2000/-2000 lines)" {
				b.Fatalf("unexpected diff: %q", d)
			}
		}
	})
	if bpo := rwRes.AllocedBytesPerOp(); bpo > 80_000 {
		t.Fatalf("formatDiffBytesWithCache(auto, 2000-line rewrite) allocated %d B/op, want <= 80000 (baseline was ~274 KB/op)", bpo)
	}

	// Verify hasEnoughCommonLines avoids map[string]int (~111 KB/op baseline).
	rwOldLines := strings.Split(rwOld, "\n")
	rwNewLines := strings.Split(rwNew, "\n")
	hashRes := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if hasEnoughCommonLines(rwOldLines, rwNewLines, 1250) {
				b.Fatal("expected false for disjoint rewrite")
			}
		}
	})
	if bpo := hashRes.AllocedBytesPerOp(); bpo > 40_000 {
		t.Fatalf("hasEnoughCommonLines(2000-line rewrite) allocated %d B/op, want <= 40000 (baseline map[string]int was ~111 KB/op)", bpo)
	}
}

func TestDiffPoolsConcurrent(t *testing.T) {
	smallOld, smallNew := makeSmallFarApartPair(500)
	rwOld, rwNew := makeRewritePair(500)
	smallOldBytes, smallNewBytes := []byte(smallOld), []byte(smallNew)
	rwOldBytes, rwNewBytes := []byte(rwOld), []byte(rwNew)
	rwOldLines := strings.Split(rwOld, "\n")
	rwNewLines := strings.Split(rwNew, "\n")

	wantSmallAuto := (&sandbox{diffMode: "auto"}).formatDiffBytesWithCache("", "app.go", smallOldBytes, smallNewBytes, false)
	wantRwAuto := (&sandbox{diffMode: "auto"}).formatDiffBytesWithCache("", "app.go", rwOldBytes, rwNewBytes, false)
	wantSmallStat := (&sandbox{diffMode: "stat"}).formatDiffBytesWithCache("", "app.go", smallOldBytes, smallNewBytes, false)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				if got := (&sandbox{diffMode: "auto"}).formatDiffBytesWithCache("", "app.go", smallOldBytes, smallNewBytes, false); got != wantSmallAuto {
					t.Errorf("concurrent small auto mismatch")
					return
				}
				if got := (&sandbox{diffMode: "auto"}).formatDiffBytesWithCache("", "app.go", rwOldBytes, rwNewBytes, false); got != wantRwAuto {
					t.Errorf("concurrent rewrite auto mismatch")
					return
				}
				if got := (&sandbox{diffMode: "stat"}).formatDiffBytesWithCache("", "app.go", smallOldBytes, smallNewBytes, false); got != wantSmallStat {
					t.Errorf("concurrent small stat mismatch")
					return
				}
				if hasEnoughCommonLines(rwOldLines, rwNewLines, 250) {
					t.Errorf("concurrent hasEnoughCommonLines unexpectedly returned true")
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestMyersFormatUnifiedDiffMatchesReference(t *testing.T) {
	// Helper to build two slices with two single-line edits separated by `gap` unchanged lines.
	makeTwoHunkPair := func(gap int) ([]string, []string) {
		n := 10 + gap + 10
		a := makeNumberedLines(n, "ctx")
		b := append([]string(nil), a...)
		b[4] = "edit-first"
		b[4+1+gap] = "edit-second"
		return a, b
	}

	// Massive rewrite exceeding myersHardCapD (foundD < 0 via early abort / cap).
	pfx := makeNumberedLines(5, "pfx")
	sfx := makeNumberedLines(5, "sfx")
	rwA := append(append(append([]string(nil), pfx...), makeNumberedLines(900, "old")...), sfx...)
	rwB := append(append(append([]string(nil), pfx...), makeNumberedLines(1100, "new")...), sfx...)

	// |n - m| > myersHardCapD (immediate fallback before Myers forward).
	lenDiffA := append(append(append([]string(nil), pfx...), makeNumberedLines(10, "a")...), sfx...)
	lenDiffB := append(append(append([]string(nil), pfx...), makeNumberedLines(1600, "b")...), sfx...)

	// Multi-hunk edit with >20 changed lines to exercise maxDiffLines truncation across hunks.
	multiTruncA := makeNumberedLines(120, "base")
	multiTruncB := append([]string(nil), multiTruncA...)
	for i := 5; i < 12; i++ {
		multiTruncB[i] = fmt.Sprintf("h1-%d", i)
	}
	for i := 40; i < 48; i++ {
		multiTruncB[i] = fmt.Sprintf("h2-%d", i)
	}
	for i := 80; i < 86; i++ {
		multiTruncB[i] = fmt.Sprintf("h3-%d", i)
	}

	// Exact boundary where trailing context immediately follows the maxDiffLines-th change.
	exactBoundA := makeNumberedLines(30, "line")
	exactBoundB := append([]string(nil), exactBoundA...)
	for i := 5; i < 10; i++ { // 5 deletes + 5 inserts = 10 changed lines
		exactBoundB[i] = fmt.Sprintf("mod-%d", i)
	}

	gap0A, gap0B := makeTwoHunkPair(0)
	gap5A, gap5B := makeTwoHunkPair(5)
	gap6A, gap6B := makeTwoHunkPair(6)
	gap7A, gap7B := makeTwoHunkPair(7)
	gap8A, gap8B := makeTwoHunkPair(8)

	cases := []struct {
		name string
		a    []string
		b    []string
	}{
		{"nil_nil", nil, nil},
		{"empty_empty", []string{}, []string{}},
		{"empty_string_same", []string{""}, []string{""}},
		{"nil_to_lines", nil, []string{"x", "y", "z"}},
		{"lines_to_nil", []string{"x", "y", "z"}, nil},
		{"identical_lines", makeNumberedLines(12, "same"), makeNumberedLines(12, "same")},
		{"pure_insert_start", []string{"a", "b", "c", "d"}, []string{"i1", "i2", "a", "b", "c", "d"}},
		{"pure_insert_middle", []string{"a", "b", "c", "d", "e", "f"}, []string{"a", "b", "c", "i1", "i2", "d", "e", "f"}},
		{"pure_insert_end", []string{"a", "b", "c", "d"}, []string{"a", "b", "c", "d", "i1", "i2"}},
		{"pure_delete_start", []string{"d1", "d2", "a", "b", "c", "d"}, []string{"a", "b", "c", "d"}},
		{"pure_delete_middle", []string{"a", "b", "c", "d1", "d2", "d", "e", "f"}, []string{"a", "b", "c", "d", "e", "f"}},
		{"pure_delete_end", []string{"a", "b", "c", "d", "d1", "d2"}, []string{"a", "b", "c", "d"}},
		{"adjacent_hunks_gap_0", gap0A, gap0B},
		{"adjacent_hunks_gap_5", gap5A, gap5B},
		{"adjacent_hunks_gap_6_merged", gap6A, gap6B},
		{"adjacent_hunks_gap_7_split", gap7A, gap7B},
		{"adjacent_hunks_gap_8_split", gap8A, gap8B},
		{"multi_hunk_truncation", multiTruncA, multiTruncB},
		{"exact_maxDiffLines_boundary", exactBoundA, exactBoundB},
		{"massive_rewrite_fallback", rwA, rwB},
		{"abs_len_diff_fallback", lenDiffA, lenDiffB},
	}

	maxTraceDs := []int{-1, 0, 25}
	maxDiffLinesOpts := []int{-1, 0, 10, 20, 60}
	baseLines := []int{0, 1, 42}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, maxTraceD := range maxTraceDs {
				refRes := myersLineDiffWithLimit(tc.a, tc.b, maxTraceD)
				for _, maxDiffLines := range maxDiffLinesOpts {
					for _, baseLine := range baseLines {
						got := myersFormatUnifiedDiff("pkg/sample.go", tc.a, tc.b, maxTraceD, maxDiffLines, baseLine)
						if got.added != refRes.added || got.removed != refRes.removed {
							t.Fatalf("maxTraceD=%d counts mismatch: got (+%d/-%d), want (+%d/-%d)",
								maxTraceD, got.added, got.removed, refRes.added, refRes.removed)
						}
						if got.hasDiff != refRes.hasOps {
							t.Fatalf("maxTraceD=%d hasDiff=%v, want hasOps=%v", maxTraceD, got.hasDiff, refRes.hasOps)
						}
						if got.hasDiff {
							want := formatSimpleDiffFromOpsWithOffset("pkg/sample.go", refRes.ops, maxDiffLines, baseLine)
							if got.diff != want {
								t.Fatalf("maxTraceD=%d maxDiffLines=%d baseLine=%d diff mismatch:\ngot:\n%s\nwant:\n%s",
									maxTraceD, maxDiffLines, baseLine, got.diff, want)
							}
						} else if got.diff != "" {
							t.Fatalf("maxTraceD=%d expected empty diff when hasDiff=false, got %q", maxTraceD, got.diff)
						}
					}
				}
			}
		})
	}
}

func TestFormatDiffAutoSmallEditDirectHunkAllocs(t *testing.T) {
	smallOld, smallNew := makeSmallFarApartPair(2000)
	smallOldBytes, smallNewBytes := []byte(smallOld), []byte(smallNew)

	// Warm up sync.Pools before measuring allocations.
	_ = (&sandbox{diffMode: "auto"}).formatDiffBytesWithCache("", "app.go", smallOldBytes, smallNewBytes, false)

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			sb := &sandbox{diffMode: "auto"}
			if d := sb.formatDiffBytesWithCache("", "app.go", smallOldBytes, smallNewBytes, false); d == "" {
				b.Fatal("empty diff")
			}
		}
	})
	// Before direct hunk formatting, myersBuildResult allocated ~49 KB/op for []diffOp (~50.6 KB/op total, 13 allocs/op).
	if bpo := res.AllocedBytesPerOp(); bpo > 4096 {
		t.Fatalf("formatDiffBytesWithCache(auto, 2000-line small edit) allocated %d B/op, want <= 4096 (O(N+D) []diffOp allocation regressed)", bpo)
	}
	if allocs := res.AllocsPerOp(); allocs > 6 {
		t.Fatalf("formatDiffBytesWithCache(auto, 2000-line small edit) allocated %d allocs/op, want <= 6", allocs)
	}
}



