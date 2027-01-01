package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestGrepManyWaveBarrierEquivalence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		numFiles int
	}{
		{name: "sequential_n_le_4", numFiles: 4},
		{name: "parallel_n_gt_4", numFiles: 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			pkgDir := filepath.Join(root, "pkg")
			mustMkdirAll(t, pkgDir)

			for i := range tc.numFiles {
				var sb strings.Builder
				fmt.Fprintf(&sb, "package pkg\n\nfunc Fn_%04d() {\n", i)
				// Common pattern 1: matches every file (2 hits per file).
				fmt.Fprintf(&sb, "\t_ = COMMON_ALPHA_first(%d)\n", i)
				fmt.Fprintf(&sb, "\t_ = COMMON_ALPHA_second(%d)\n", i)
				// Common pattern 2: matches every 2nd file.
				if i%2 == 0 {
					fmt.Fprintf(&sb, "\t_ = COMMON_BETA(%d)\n", i)
				}
				// Exact-cap pattern: matches exactly 2 times total (files 0 and last).
				if i == 0 || i == tc.numFiles-1 {
					fmt.Fprintf(&sb, "\t_ = EXACT_CAP_TOKEN(%d)\n", i)
				}
				// Rare late pattern: matches only near the end of the file list.
				if i == tc.numFiles-1 || (tc.numFiles > 10 && (i == tc.numFiles-5 || i == tc.numFiles-10)) {
					fmt.Fprintf(&sb, "\t_ = RARE_LATE_TOKEN(%d)\n", i)
				}
				sb.WriteString("}\n")
				mustWriteFile(t, filepath.Join(pkgDir, fmt.Sprintf("f%04d.go", i)), sb.String())
			}

			res := runCodeExec(ExecRequest{
				ReadOnly: true,
				Cwd:      root,
				Code: `
var res = fs.grepMany([
  { pattern: "COMMON_ALPHA_\\w+", name: "alpha", maxHits: 3 },
  { pattern: "COMMON_BETA", name: "beta", maxHits: 2 },
  { pattern: "EXACT_CAP_TOKEN", name: "exact", maxHits: 2 },
  { pattern: "RARE_LATE_TOKEN", name: "rare", maxHits: 5 },
  { pattern: "NO_SUCH_PATTERN_XYZ", name: "none", maxHits: 5 }
], "**/*.go");
JSON.stringify({ totalHits: res.totalHits, truncated: res.truncated, items: res });
`,
			})
			if res.Error != "" {
				t.Fatalf("fs.grepMany error: %s", res.Error)
			}

			var got struct {
				TotalHits int              `json:"totalHits"`
				Truncated bool             `json:"truncated"`
				Items     []grepManyResult `json:"items"`
			}
			if err := json.Unmarshal([]byte(res.Result.(string)), &got); err != nil {
				t.Fatalf("unmarshal result: %v", err)
			}

			// Compute deterministic sequential reference baseline using walkEntries.
			refSb := &sandbox{
				ctx:             context.Background(),
				root:            root,
				realRoot:        root,
				originals:       make(map[string]origFileSnap),
				absByRel:        make(map[string]string),
				committedOnDisk: make(map[string]bool),
				staged:          make(map[string][]byte),
				ledger:          newExecLedger(),
			}
			entries, _, err := refSb.walkEntries("**/*.go", 2000, nil)
			if err != nil {
				t.Fatalf("walkEntries: %v", err)
			}

			type refSpec struct {
				pattern string
				name    string
				maxHits int
			}
			specs := []refSpec{
				{pattern: `COMMON_ALPHA_\w+`, name: "alpha", maxHits: 3},
				{pattern: `COMMON_BETA`, name: "beta", maxHits: 2},
				{pattern: `EXACT_CAP_TOKEN`, name: "exact", maxHits: 2},
				{pattern: `RARE_LATE_TOKEN`, name: "rare", maxHits: 5},
				{pattern: `NO_SUCH_PATTERN_XYZ`, name: "none", maxHits: 5},
			}

			wantTotalHits := 0
			wantAnyTrunc := false
			if len(got.Items) != len(specs) {
				t.Fatalf("got %d items, want %d", len(got.Items), len(specs))
			}

			for i, sp := range specs {
				re := regexp.MustCompile(sp.pattern)
				var allHits []grepManyHit
				for _, entry := range entries {
					data, err := os.ReadFile(entry.abs)
					if err != nil {
						t.Fatalf("read %s: %v", entry.abs, err)
					}
					lines := strings.Split(string(data), "\n")
					for lineIdx, line := range lines {
						if re.MatchString(line) {
							trimmed := strings.TrimSpace(line)
							if len(trimmed) > 200 {
								trimmed = trimmed[:200] + "..."
							}
							allHits = append(allHits, grepManyHit{
								File: entry.rel,
								Line: lineIdx + 1,
								Text: trimmed,
							})
						}
					}
				}
				wantTrunc := len(allHits) > sp.maxHits
				wantHits := allHits
				if wantTrunc {
					wantHits = allHits[:sp.maxHits]
				}
				if wantHits == nil {
					wantHits = []grepManyHit{}
				}
				wantTotalHits += len(wantHits)
				if wantTrunc {
					wantAnyTrunc = true
				}

				item := got.Items[i]
				if item.Name != sp.name || item.Count != len(wantHits) || item.Truncated != wantTrunc {
					t.Fatalf("pattern %q: got {name:%q count:%d trunc:%v}, want {name:%q count:%d trunc:%v}",
						sp.pattern, item.Name, item.Count, item.Truncated, sp.name, len(wantHits), wantTrunc)
				}
				if !slices.Equal(item.Hits, wantHits) {
					t.Fatalf("pattern %q: hits mismatch\ngot:  %+v\nwant: %+v", sp.pattern, item.Hits, wantHits)
				}
			}

			if got.TotalHits != wantTotalHits || got.Truncated != wantAnyTrunc {
				t.Fatalf("top-level props: got {totalHits:%d truncated:%v}, want {totalHits:%d truncated:%v}",
					got.TotalHits, got.Truncated, wantTotalHits, wantAnyTrunc)
			}
		})
	}
}

func TestGrepManyEarlyStopPreservesReadQuota(t *testing.T) {
	root := t.TempDir()
	pkgDir := filepath.Join(root, "pkg")
	mustMkdirAll(t, pkgDir)

	// 160 files * ~512 KiB each = ~80 MiB total (> 64 MiB maxReadBytesPerExec),
	// while each file is well under maxScanFileBytes (4 MiB).
	const numFiles = 160
	padLine := "// " + strings.Repeat("x", 100) + "\n"
	padding := strings.Repeat(padLine, 5000) // ~520 KiB per file
	for i := range numFiles {
		content := fmt.Sprintf("package pkg\n// EARLY_A_%04d\n// EARLY_B_%04d\n%s", i, i, padding)
		mustWriteFile(t, filepath.Join(pkgDir, fmt.Sprintf("big%04d.go", i)), content)
	}

	// End-to-end fs.grepMany must stop after saturating early waves and never
	// hit the 64 MiB read quota.
	res := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      root,
		Code: `
var res = fs.grepMany(["EARLY_A_", "EARLY_B_"], "**/*.go", { maxHits: 3 });
JSON.stringify({ totalHits: res.totalHits, truncated: res.truncated, items: res });
`,
	})
	if res.Error != "" {
		t.Fatalf("expected fs.grepMany to stop early without exceeding read quota, got error: %s", res.Error)
	}

	var got struct {
		TotalHits int              `json:"totalHits"`
		Truncated bool             `json:"truncated"`
		Items     []grepManyResult `json:"items"`
	}
	if err := json.Unmarshal([]byte(res.Result.(string)), &got); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if got.TotalHits != 6 || !got.Truncated || len(got.Items) != 2 {
		t.Fatalf("unexpected grepMany result: totalHits=%d truncated=%v len=%d", got.TotalHits, got.Truncated, len(got.Items))
	}
	for idx, item := range got.Items {
		if item.Count != 3 || !item.Truncated {
			t.Fatalf("item %d: got count=%d truncated=%v, want count=3 truncated=true", idx, item.Count, item.Truncated)
		}
		for hIdx, hit := range item.Hits {
			wantFile := fmt.Sprintf("pkg/big%04d.go", hIdx)
			if hit.File != wantFile {
				t.Fatalf("item %d hit %d: got file %q, want %q", idx, hIdx, hit.File, wantFile)
			}
		}
	}

	// Verify directly on sandbox.scanEntriesParallelUntil that execLedger bytes
	// charged scale with the saturating wave rather than all 160 files.
	sb := &sandbox{
		ctx:             context.Background(),
		root:            root,
		realRoot:        root,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}
	entries, _, err := sb.walkEntries("**/*.go", 2000, nil)
	if err != nil {
		t.Fatalf("walkEntries: %v", err)
	}
	workers := min(max(runtime.NumCPU(), 2), maxWaveWorkers, len(entries))
	perFileHits := make([]int, len(entries))
	totalHits := 0
	if _, err := sb.scanEntriesParallelUntil(entries, func(idx int, rel string, data []byte) {
		perFileHits[idx] = 1
	}, func(start, end int) bool {
		for i := start; i < end; i++ {
			totalHits += perFileHits[i]
		}
		return totalHits >= 4
	}); err != nil {
		t.Fatalf("scanEntriesParallelUntil unexpected error: %v", err)
	}
	charged := maxReadBytesPerExec - sb.ledger.remainingReadBytes()
	// At most wave 1 (workers) + wave 2 (2*workers) files should have been read;
	// for workers >= 4, wave 1 alone satisfies totalHits >= 4.
	maxExpectedFiles := workers
	if workers < 4 {
		maxExpectedFiles = workers + 2*workers
	}
	maxExpectedBytes := int64(maxExpectedFiles) * 600 * 1024
	if charged <= 0 || charged > maxExpectedBytes {
		t.Fatalf("charged read bytes = %d, want in (0, %d] (workers=%d)", charged, maxExpectedBytes, workers)
	}

	// Verify that when patterns never saturate, errReadQuotaExceeded is still propagated.
	sbQuota := &sandbox{
		ctx:             context.Background(),
		root:            root,
		realRoot:        root,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}
	_, err = sbQuota.scanEntriesParallelUntil(entries, func(idx int, rel string, data []byte) {
	}, func(start, end int) bool {
		return false
	})
	if !errors.Is(err, errReadQuotaExceeded) {
		t.Fatalf("expected errReadQuotaExceeded when scanning all 80 MiB without stopping, got: %v", err)
	}
}

func TestGrepManyEmptyArrayValidatesOptions(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		code string
		want string
	}{
		{"unknown opt", `fs.grepMany([], { bogus: 1 })`, `"bogus"`},
		{"non-object opt", `fs.grepMany([], true)`, "second argument must be a glob string, options object, or positive integer"},
		{"swapped unknown opt", `fs.grepMany("*.go", [], { bogus: 1 })`, `"bogus"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := runCodeExec(ExecRequest{Cwd: dir, ReadOnly: true, Code: tc.code})
			if r.Error == "" || !strings.Contains(r.Error, "TypeError") || !strings.Contains(r.Error, tc.want) {
				t.Fatalf("%s: expected TypeError containing %q, got %q", tc.name, tc.want, r.Error)
			}
		})
	}
	rValid := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `({ a: fs.grepMany([]), b: fs.grepMany([], { ignoreCase: true }), c: fs.grepMany([], null) })`,
	})
	if rValid.Error != "" {
		t.Fatalf("valid empty grepMany failed: %s", rValid.Error)
	}
}
