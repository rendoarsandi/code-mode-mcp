package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

type zipGrepTestResult struct {
	Hits                 []zipGrepHit `json:"hits"`
	Truncated            bool         `json:"truncated"`
	HasSkippedLarge      bool         `json:"hasSkippedLarge"`
	SkippedLargeEntries  int          `json:"skippedLargeEntries"`
	HasSkippedBinary     bool         `json:"hasSkippedBinary"`
	SkippedBinaryEntries int          `json:"skippedBinaryEntries"`
}

// sequentialZipGrepRef mirrors the original single-goroutine zip.grep behavior
// so equivalence tests can verify identical hits, truncation, and skip counters.
func sequentialZipGrepRef(tb testing.TB, zipPath, pattern, globPat string, ignore []string, maxCount int, includeBinary bool) zipGrepTestResult {
	tb.Helper()
	re := regexp.MustCompile(pattern)
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		tb.Fatalf("open zip %s: %v", zipPath, err)
	}
	defer zr.Close()

	if globPat == "" {
		globPat = "**/*"
	}
	if maxCount <= 0 {
		maxCount = 200
	}
	includeGlob := compileGlob(globPat)
	ignoreGlobs := compileGlobSet(ignore)

	hits := make([]zipGrepHit, 0, 32)
	truncated := false
	skippedLarge := 0
	skippedBinary := 0

	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name := filepath.ToSlash(f.Name)
		matchName := strings.TrimPrefix(name, "./")
		if ignoreGlobs.matchNormalized(matchName) {
			continue
		}
		if !includeGlob.matchNormalized(matchName) {
			continue
		}
		if f.UncompressedSize64 > uint64(defaultZipMaxReadBytes) {
			skippedLarge++
			continue
		}
		data, _, exceeded, err := readZipFileLimited(f, defaultZipMaxReadBytes)
		if err != nil {
			continue
		}
		if exceeded {
			skippedLarge++
			continue
		}
		if !includeBinary && bytes.IndexByte(data, 0) != -1 {
			skippedBinary++
			continue
		}
		lines := strings.Split(string(data), "\n")
		for li, line := range lines {
			if re.MatchString(line) {
				if len(hits) >= maxCount {
					truncated = true
					break
				}
				trimmed := strings.TrimSpace(line)
				if len(trimmed) > 200 {
					trimmed = trimmed[:200] + "..."
				}
				hits = append(hits, zipGrepHit{
					Entry: name,
					Line:  li + 1,
					Text:  trimmed,
				})
			}
		}
		if truncated {
			break
		}
	}

	return zipGrepTestResult{
		Hits:                 hits,
		Truncated:            truncated,
		HasSkippedLarge:      skippedLarge > 0,
		SkippedLargeEntries:  skippedLarge,
		HasSkippedBinary:     skippedBinary > 0,
		SkippedBinaryEntries: skippedBinary,
	}
}

func runZipGrepJS(tb testing.TB, dir string, readOnly bool, jsArgs string) zipGrepTestResult {
	tb.Helper()
	code := fmt.Sprintf(`
		var hits = zip.grep(%s);
		({
			hits: Array.prototype.slice.call(hits),
			truncated: hits.truncated,
			hasSkippedLarge: Object.prototype.hasOwnProperty.call(hits, "skippedLargeEntries"),
			skippedLargeEntries: hits.skippedLargeEntries || 0,
			hasSkippedBinary: Object.prototype.hasOwnProperty.call(hits, "skippedBinaryEntries"),
			skippedBinaryEntries: hits.skippedBinaryEntries || 0
		});
	`, jsArgs)
	res := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: readOnly,
		Code:     code,
	})
	if res.Error != "" {
		tb.Fatalf("zip.grep(%s) failed: %s", jsArgs, res.Error)
	}
	raw, err := json.Marshal(res.Result)
	if err != nil {
		tb.Fatalf("marshal result: %v", err)
	}
	var out zipGrepTestResult
	if err := json.Unmarshal(raw, &out); err != nil {
		tb.Fatalf("unmarshal result %s: %v", string(raw), err)
	}
	if out.Hits == nil {
		out.Hits = []zipGrepHit{}
	}
	return out
}

func assertZipGrepEqual(t *testing.T, label string, got, want zipGrepTestResult) {
	t.Helper()
	if got.Truncated != want.Truncated {
		t.Errorf("%s: truncated=%v, want %v", label, got.Truncated, want.Truncated)
	}
	if got.HasSkippedLarge != want.HasSkippedLarge || got.SkippedLargeEntries != want.SkippedLargeEntries {
		t.Errorf("%s: skippedLarge=(has=%v, n=%d), want (has=%v, n=%d)",
			label, got.HasSkippedLarge, got.SkippedLargeEntries, want.HasSkippedLarge, want.SkippedLargeEntries)
	}
	if got.HasSkippedBinary != want.HasSkippedBinary || got.SkippedBinaryEntries != want.SkippedBinaryEntries {
		t.Errorf("%s: skippedBinary=(has=%v, n=%d), want (has=%v, n=%d)",
			label, got.HasSkippedBinary, got.SkippedBinaryEntries, want.HasSkippedBinary, want.SkippedBinaryEntries)
	}
	if len(got.Hits) != len(want.Hits) {
		t.Fatalf("%s: len(hits)=%d, want %d\ngot:  %+v\nwant: %+v", label, len(got.Hits), len(want.Hits), got.Hits, want.Hits)
	}
	for i := range want.Hits {
		if got.Hits[i] != want.Hits[i] {
			t.Errorf("%s: hit[%d]=%+v, want %+v", label, i, got.Hits[i], want.Hits[i])
		}
	}
}

type zipTestEntry struct {
	name  string
	data  []byte
	isDir bool
}

func writeTestZip(tb testing.TB, zipPath string, entries []zipTestEntry) {
	tb.Helper()
	f, err := os.Create(zipPath)
	if err != nil {
		tb.Fatalf("create %s: %v", zipPath, err)
	}
	zw := zip.NewWriter(f)
	for _, e := range entries {
		if e.isDir {
			name := e.name
			if !strings.HasSuffix(name, "/") {
				name += "/"
			}
			if _, err := zw.Create(name); err != nil {
				tb.Fatalf("create dir entry %s: %v", name, err)
			}
			continue
		}
		w, err := zw.Create(e.name)
		if err != nil {
			tb.Fatalf("create entry %s: %v", e.name, err)
		}
		if _, err := w.Write(e.data); err != nil {
			tb.Fatalf("write entry %s: %v", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		tb.Fatalf("close zip writer: %v", err)
	}
	if err := f.Close(); err != nil {
		tb.Fatalf("close zip file: %v", err)
	}
}

func TestZipGrepEquivalenceAndRace(t *testing.T) {
	tmp := t.TempDir()
	zipPath := filepath.Join(tmp, "mixed.apk")

	oversized := bytes.Repeat([]byte("A"), defaultZipMaxReadBytes+64)
	longLine := "   NEEDLE_LONG " + strings.Repeat("x", 250) + "   "

	var entries []zipTestEntry
	// Directory entry (should be skipped).
	entries = append(entries, zipTestEntry{name: "res/", isDir: true})
	// Header-oversized entry BEFORE any matches.
	entries = append(entries, zipTestEntry{name: "assets/huge_before.txt", data: oversized})
	// Binary entry BEFORE matches.
	entries = append(entries, zipTestEntry{name: "classes_before.dex", data: []byte{'d', 'e', 'x', 0x00, 'N', 'E', 'E', 'D', 'L', 'E'}})
	// Empty file.
	entries = append(entries, zipTestEntry{name: "res/empty.txt", data: nil})
	// Ignored vendor entry.
	entries = append(entries, zipTestEntry{name: "vendor/skip.txt", data: []byte("NEEDLE in vendor\n")})

	// 24 text entries interleaved with binary and oversized entries to exercise
	// multi-wave parallel scanning and truncation boundaries.
	for i := 0; i < 24; i++ {
		name := fmt.Sprintf("src/file_%02d.txt", i)
		var b strings.Builder
		b.WriteString(fmt.Sprintf("header %02d\r\n", i))
		if i%2 == 0 {
			b.WriteString(fmt.Sprintf("  NEEDLE match A in %02d  \r\n", i))
			b.WriteString(fmt.Sprintf("\tNEEDLE match B in %02d\n", i))
		}
		if i == 4 {
			b.WriteString(longLine + "\n")
		}
		if i == 10 {
			// Trailing newline edge case with empty last line.
			b.WriteString("tail line\n")
		} else {
			b.WriteString("tail line")
		}
		entries = append(entries, zipTestEntry{name: name, data: []byte(b.String())})

		if i == 3 {
			entries = append(entries, zipTestEntry{name: "assets/bin_mid.bin", data: []byte{0x01, 0x00, 'N', 'E', 'E', 'D', 'L', 'E'}})
			entries = append(entries, zipTestEntry{name: "assets/huge_mid.txt", data: oversized})
		}
		if i == 15 {
			entries = append(entries, zipTestEntry{name: "assets/bin_late.bin", data: []byte{0x02, 0x00, 'N', 'E', 'E', 'D', 'L', 'E'}})
			entries = append(entries, zipTestEntry{name: "assets/huge_late.txt", data: oversized})
		}
	}
	// Trailing oversized entry at the very end of the archive.
	entries = append(entries, zipTestEntry{name: "assets/huge_tail.txt", data: oversized})

	writeTestZip(t, zipPath, entries)

	// Small archive (<= 4 candidates) to verify sequential fast path too.
	smallZipPath := filepath.Join(tmp, "small.zip")
	writeTestZip(t, smallZipPath, []zipTestEntry{
		{name: "huge_0.txt", data: oversized},
		{name: "a.txt", data: []byte("one\nNEEDLE 1\nNEEDLE 2\n")},
		{name: "bin.dat", data: []byte{0x00, 'N', 'E', 'E', 'D', 'L', 'E'}},
		{name: "b.txt", data: []byte("NEEDLE 3\nNEEDLE 4\n")},
		{name: "huge_1.txt", data: oversized},
	})

	cases := []struct {
		name          string
		zipFile       string
		jsArgs        string
		pattern       string
		globPat       string
		ignore        []string
		maxCount      int
		includeBinary bool
	}{
		{
			name:     "zero_match_multi_wave",
			zipFile:  zipPath,
			jsArgs:   `"mixed.apk", "NO_SUCH_TOKEN_9999"`,
			pattern:  "NO_SUCH_TOKEN_9999",
			maxCount: 200,
		},
		{
			name:     "partial_match_all_hits",
			zipFile:  zipPath,
			jsArgs:   `"mixed.apk", "NEEDLE", { ignore: ["vendor/**"] }`,
			pattern:  "NEEDLE",
			ignore:   []string{"vendor/**"},
			maxCount: 200,
		},
		{
			name:     "truncated_early_before_mid_skips",
			zipFile:  zipPath,
			jsArgs:   `"mixed.apk", "NEEDLE", { ignore: ["vendor/**"], maxHits: 3 }`,
			pattern:  "NEEDLE",
			ignore:   []string{"vendor/**"},
			maxCount: 3,
		},
		{
			name:     "truncated_exact_entry_boundary_before_mid_skips",
			zipFile:  zipPath,
			jsArgs:   `"mixed.apk", "NEEDLE", { ignore: ["vendor/**"], maxHits: 4 }`,
			pattern:  "NEEDLE",
			ignore:   []string{"vendor/**"},
			maxCount: 4,
		},
		{
			name:     "truncated_after_mid_skips_before_late_skips",
			zipFile:  zipPath,
			jsArgs:   `"mixed.apk", "NEEDLE", { ignore: ["vendor/**"], maxHits: 10 }`,
			pattern:  "NEEDLE",
			ignore:   []string{"vendor/**"},
			maxCount: 10,
		},
		{
			name:          "include_binary_true",
			zipFile:       zipPath,
			jsArgs:        `"mixed.apk", "NEEDLE", { ignore: ["vendor/**"], includeBinary: true }`,
			pattern:       "NEEDLE",
			ignore:        []string{"vendor/**"},
			maxCount:      200,
			includeBinary: true,
		},
		{
			name:     "glob_subset_and_long_line",
			zipFile:  zipPath,
			jsArgs:   `"mixed.apk", "NEEDLE_LONG", "src/*.txt"`,
			pattern:  "NEEDLE_LONG",
			globPat:  "src/*.txt",
			maxCount: 200,
		},
		{
			name:     "empty_line_regex_on_empty_and_trailing_newline",
			zipFile:  zipPath,
			jsArgs:   `"mixed.apk", "^$", { glob: "res/*.txt" }`,
			pattern:  "^$",
			globPat:  "res/*.txt",
			maxCount: 200,
		},
		{
			name:     "small_fast_path_full",
			zipFile:  smallZipPath,
			jsArgs:   `"small.zip", "NEEDLE"`,
			pattern:  "NEEDLE",
			maxCount: 200,
		},
		{
			name:     "small_fast_path_truncated_exact_boundary",
			zipFile:  smallZipPath,
			jsArgs:   `"small.zip", "NEEDLE", { maxHits: 2 }`,
			pattern:  "NEEDLE",
			maxCount: 2,
		},
		{
			name:     "small_fast_path_zero_match",
			zipFile:  smallZipPath,
			jsArgs:   `"small.zip", "ABSENT"`,
			pattern:  "ABSENT",
			maxCount: 200,
		},
	}

	for _, tc := range cases {
		for _, readOnly := range []bool{true, false} {
			mode := "exec"
			if readOnly {
				mode = "read"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				want := sequentialZipGrepRef(t, tc.zipFile, tc.pattern, tc.globPat, tc.ignore, tc.maxCount, tc.includeBinary)
				got := runZipGrepJS(t, tmp, readOnly, tc.jsArgs)
				assertZipGrepEqual(t, tc.name+"/"+mode, got, want)
			})
		}
	}
}

func makeBenchZip200x32KiB(tb testing.TB, earlyHits bool) string {
	tb.Helper()
	dir := tb.TempDir()
	zipPath := filepath.Join(dir, "bench.zip")

	// Build a 32 KiB text payload (~512 lines of 64 bytes each).
	var base strings.Builder
	for line := 0; line < 512; line++ {
		fmt.Fprintf(&base, "line_%04d_payload_alpha_beta_gamma_delta_epsilon_zeta_eta_theta\n", line)
	}
	baseBytes := []byte(base.String())

	f, err := os.Create(zipPath)
	if err != nil {
		tb.Fatalf("create bench zip: %v", err)
	}
	zw := zip.NewWriter(f)
	for i := 0; i < 200; i++ {
		w, err := zw.Create(fmt.Sprintf("pkg/entry_%03d.txt", i))
		if err != nil {
			tb.Fatalf("create entry %d: %v", i, err)
		}
		if earlyHits && i < 10 {
			// Put 2 hits per early entry so maxHits=10 triggers early wave stop.
			payload := make([]byte, 0, len(baseBytes)+64)
			payload = append(payload, []byte("BENCH_TARGET_HIT_1\nBENCH_TARGET_HIT_2\n")...)
			payload = append(payload, baseBytes...)
			if _, err := w.Write(payload); err != nil {
				tb.Fatalf("write entry %d: %v", i, err)
			}
		} else {
			if _, err := w.Write(baseBytes); err != nil {
				tb.Fatalf("write entry %d: %v", i, err)
			}
		}
	}
	if err := zw.Close(); err != nil {
		tb.Fatalf("close zip writer: %v", err)
	}
	if err := f.Close(); err != nil {
		tb.Fatalf("close zip file: %v", err)
	}
	return dir
}

func TestReadZipFileLimitedBoundary(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "bounds.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "exact.txt", data: bytes.Repeat([]byte("a"), 128)},
		{name: "over.txt", data: bytes.Repeat([]byte("b"), 129)},
	})

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()

	data, _, exceeded, err := readZipFileLimited(zr.File[0], 128)
	if err != nil || exceeded || len(data) != 128 {
		t.Fatalf("exact boundary: got len=%d exceeded=%v err=%v, want len=128 exceeded=false err=nil", len(data), exceeded, err)
	}
	data, _, exceeded, err = readZipFileLimited(zr.File[1], 128)
	if err != nil || !exceeded || data != nil {
		t.Fatalf("over boundary: got data=%v exceeded=%v err=%v, want data=nil exceeded=true err=nil", data, exceeded, err)
	}
}

func TestZipGrepContextCancelled(t *testing.T) {
	dir := makeBenchZip200x32KiB(t, false)
	zr, err := zip.OpenReader(filepath.Join(dir, "bench.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	re := regexp.MustCompile("NO_SUCH_SYMBOL")
	_, _, _, _, err = grepZipArchive(ctx, nil, &zr.Reader, re, compileGlob("**/*"), compileGlobSet(nil), 200, false)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func BenchmarkZipGrep_ZeroMatch_200x32KiB(b *testing.B) {
	dir := makeBenchZip200x32KiB(b, false)
	benchSearchCode(b, dir, `zip.grep("bench.zip", "NO_SUCH_SYMBOL_XYZ_12345");`)
}

func BenchmarkZipGrep_EarlyCap_MaxHits10(b *testing.B) {
	dir := makeBenchZip200x32KiB(b, true)
	benchSearchCode(b, dir, `zip.grep("bench.zip", "BENCH_TARGET_HIT", { maxHits: 10 });`)
}
