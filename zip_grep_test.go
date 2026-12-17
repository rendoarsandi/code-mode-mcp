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
	for i := range 24 {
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
	for line := range 512 {
		fmt.Fprintf(&base, "line_%04d_payload_alpha_beta_gamma_delta_epsilon_zeta_eta_theta\n", line)
	}
	baseBytes := []byte(base.String())

	f, err := os.Create(zipPath)
	if err != nil {
		tb.Fatalf("create bench zip: %v", err)
	}
	zw := zip.NewWriter(f)
	for i := range 200 {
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

func TestZipGrepBinaryQuotaRegression(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "apk_like.zip")

	const (
		numBinaryEntries = 18
		binaryEntrySize  = 3900 * 1024 // ~3.9 MiB each (> 64 MiB total if fully decompressed)
	)
	binPayload := make([]byte, binaryEntrySize)
	copy(binPayload, []byte{'d', 'e', 'x', '\n', '0', '3', '9', 0x00})
	for i := 8; i < len(binPayload); i += 64 {
		binPayload[i] = 0x00
	}

	entries := make([]zipTestEntry, 0, numBinaryEntries+4)
	for i := range numBinaryEntries {
		entries = append(entries, zipTestEntry{
			name: fmt.Sprintf("lib/arm64-v8a/libnative_%02d.so", i),
			data: binPayload,
		})
	}
	for i := range 4 {
		entries = append(entries, zipTestEntry{
			name: fmt.Sprintf("res/config_%02d.xml", i),
			data: fmt.Appendf(nil, "<config>\n  <token>QUOTA_NEEDLE_%02d</token>\n</config>\n", i),
		})
	}
	writeTestZip(t, zipPath, entries)

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	defer zr.Close()

	ledger := newExecLedger()
	re := regexp.MustCompile("QUOTA_NEEDLE_")
	hits, truncated, skippedLarge, skippedBinary, err := grepZipArchive(
		context.Background(),
		ledger,
		&zr.Reader,
		re,
		compileGlob("**/*"),
		compileGlobSet(nil),
		200,
		false,
	)
	if err != nil {
		t.Fatalf("grepZipArchive unexpectedly failed (ledger read=%d): %v", ledger.fileReadBytes, err)
	}
	if truncated {
		t.Fatalf("expected truncated=false, got true")
	}
	if skippedLarge != 0 {
		t.Fatalf("expected skippedLarge=0, got %d", skippedLarge)
	}
	if skippedBinary != numBinaryEntries {
		t.Fatalf("expected skippedBinary=%d, got %d", numBinaryEntries, skippedBinary)
	}
	if len(hits) != 4 {
		t.Fatalf("expected 4 text hits, got %d: %+v", len(hits), hits)
	}
	if ledger.fileReadBytes >= 1<<20 {
		t.Fatalf("expected ledger.fileReadBytes < 1 MiB, got %d bytes", ledger.fileReadBytes)
	}

	// Verify end-to-end JS zip.grep also stays under the 64 MiB invocation quota.
	got := runZipGrepJS(t, dir, true, `"apk_like.zip", "QUOTA_NEEDLE_"`)
	if len(got.Hits) != 4 || got.SkippedBinaryEntries != numBinaryEntries || got.SkippedLargeEntries != 0 {
		t.Fatalf("unexpected JS zip.grep result: %+v", got)
	}
}

func TestReadZipFileForGrepInto(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "reader_cases.zip")

	earlyNul := bytes.Repeat([]byte("A"), 128*1024)
	earlyNul[16] = 0x00

	lateNul := bytes.Repeat([]byte("B"), 128*1024)
	lateNul[20*1024] = 0x00

	exact128 := bytes.Repeat([]byte("C"), 128)
	over129Text := bytes.Repeat([]byte("D"), 129)
	over129NulAt128 := append(bytes.Repeat([]byte("E"), 128), 0x00)
	over129EarlyNul := append([]byte{'F', 0x00}, bytes.Repeat([]byte("F"), 127)...)

	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "early_nul.bin", data: earlyNul},
		{name: "late_nul.bin", data: lateNul},
		{name: "exact_128.txt", data: exact128},
		{name: "over_129.txt", data: over129Text},
		{name: "over_129_nul_at_128.bin", data: over129NulAt128},
		{name: "over_129_early_nul.bin", data: over129EarlyNul},
		{name: "empty.txt", data: nil},
	})

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	defer zr.Close()

	byName := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		byName[f.Name] = f
	}

	t.Run("early_nul_aborts_within_sniff", func(t *testing.T) {
		buf, bytesRead, isBinary, exceeded, err := readZipFileForGrepInto(byName["early_nul.bin"], nil, defaultZipMaxReadBytes, true)
		if err != nil || !isBinary || exceeded {
			t.Fatalf("got isBinary=%v exceeded=%v err=%v, want isBinary=true exceeded=false err=nil", isBinary, exceeded, err)
		}
		if bytesRead == 0 || bytesRead > scanStreamSniffBytes {
			t.Fatalf("expected 0 < bytesRead <= %d, got %d", scanStreamSniffBytes, bytesRead)
		}
		if int64(len(buf)) != bytesRead {
			t.Fatalf("expected len(buf)=%d == bytesRead=%d", len(buf), bytesRead)
		}
	})

	t.Run("late_nul_after_first_8kib", func(t *testing.T) {
		buf, bytesRead, isBinary, exceeded, err := readZipFileForGrepInto(byName["late_nul.bin"], nil, defaultZipMaxReadBytes, true)
		if err != nil || !isBinary || exceeded {
			t.Fatalf("got isBinary=%v exceeded=%v err=%v, want isBinary=true exceeded=false err=nil", isBinary, exceeded, err)
		}
		if bytesRead <= scanStreamSniffBytes || bytesRead >= int64(len(lateNul)) {
			t.Fatalf("expected %d < bytesRead < %d, got %d", scanStreamSniffBytes, len(lateNul), bytesRead)
		}
		if int64(len(buf)) != bytesRead {
			t.Fatalf("expected len(buf)=%d == bytesRead=%d", len(buf), bytesRead)
		}
	})

	t.Run("include_binary_reads_full_entry", func(t *testing.T) {
		buf, bytesRead, isBinary, exceeded, err := readZipFileForGrepInto(byName["late_nul.bin"], nil, defaultZipMaxReadBytes, false)
		if err != nil || isBinary || exceeded {
			t.Fatalf("got isBinary=%v exceeded=%v err=%v, want all false/nil", isBinary, exceeded, err)
		}
		if bytesRead != int64(len(lateNul)) || !bytes.Equal(buf, lateNul) {
			t.Fatalf("expected full %d bytes read, got bytesRead=%d len=%d", len(lateNul), bytesRead, len(buf))
		}
	})

	t.Run("exact_max_bytes_boundaries", func(t *testing.T) {
		buf, bytesRead, isBinary, exceeded, err := readZipFileForGrepInto(byName["exact_128.txt"], nil, 128, true)
		if err != nil || isBinary || exceeded || bytesRead != 128 || len(buf) != 128 {
			t.Fatalf("exact 128: got len=%d bytesRead=%d isBinary=%v exceeded=%v err=%v", len(buf), bytesRead, isBinary, exceeded, err)
		}

		_, bytesRead, isBinary, exceeded, err = readZipFileForGrepInto(byName["over_129.txt"], nil, 128, true)
		if err != nil || isBinary || !exceeded || bytesRead != 129 {
			t.Fatalf("over 129 text: got bytesRead=%d isBinary=%v exceeded=%v err=%v", bytesRead, isBinary, exceeded, err)
		}

		_, bytesRead, isBinary, exceeded, err = readZipFileForGrepInto(byName["over_129_nul_at_128.bin"], nil, 128, true)
		if err != nil || isBinary || !exceeded || bytesRead != 129 {
			t.Fatalf("over 129 nul at index 128: got bytesRead=%d isBinary=%v exceeded=%v err=%v", bytesRead, isBinary, exceeded, err)
		}

		_, bytesRead, isBinary, exceeded, err = readZipFileForGrepInto(byName["over_129_early_nul.bin"], nil, 128, true)
		if err != nil || !isBinary || exceeded || bytesRead == 0 {
			t.Fatalf("over 129 early nul: got bytesRead=%d isBinary=%v exceeded=%v err=%v", bytesRead, isBinary, exceeded, err)
		}
	})

	t.Run("zero_max_bytes_quota_edge", func(t *testing.T) {
		_, bytesRead, isBinary, exceeded, err := readZipFileForGrepInto(byName["early_nul.bin"], nil, 0, true)
		if err != nil || isBinary || !exceeded || bytesRead != 1 {
			t.Fatalf("maxBytes=0 non-empty: got bytesRead=%d isBinary=%v exceeded=%v err=%v", bytesRead, isBinary, exceeded, err)
		}

		_, bytesRead, isBinary, exceeded, err = readZipFileForGrepInto(byName["empty.txt"], nil, 0, true)
		if err != nil || isBinary || exceeded || bytesRead != 0 {
			t.Fatalf("maxBytes=0 empty: got bytesRead=%d isBinary=%v exceeded=%v err=%v", bytesRead, isBinary, exceeded, err)
		}
	})

	t.Run("oversized_stream_early_nul_aborts_early", func(t *testing.T) {
		_, bytesRead, isBinary, exceeded, err := readZipFileForGrepInto(byName["early_nul.bin"], nil, 64*1024, true)
		if err != nil || !isBinary || exceeded {
			t.Fatalf("got isBinary=%v exceeded=%v err=%v, want isBinary=true exceeded=false err=nil", isBinary, exceeded, err)
		}
		if bytesRead > scanStreamSniffBytes {
			t.Fatalf("expected bytesRead <= %d, got %d", scanStreamSniffBytes, bytesRead)
		}
	})

	t.Run("scratch_buffer_reuse", func(t *testing.T) {
		scratch := make([]byte, 0, 32*1024)
		buf1, _, _, _, err := readZipFileForGrepInto(byName["exact_128.txt"], scratch, defaultZipMaxReadBytes, true)
		if err != nil {
			t.Fatalf("first read: %v", err)
		}
		buf2, _, _, _, err := readZipFileForGrepInto(byName["early_nul.bin"], buf1, defaultZipMaxReadBytes, true)
		if err != nil {
			t.Fatalf("second read: %v", err)
		}
		if &buf1[0] != &buf2[0] {
			t.Fatalf("expected scratch backing array to be reused across entries")
		}
	})
}

func TestZipGrepLateNulAndParallelRace(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "parallel_late_nul.zip")

	// Entry with NUL after 8 KiB and NEEDLE both before and after the NUL.
	lateNul10K := append([]byte("NEEDLE before nul\n"), bytes.Repeat([]byte("x"), 10*1024)...)
	lateNul10K = append(lateNul10K, 0x00)
	lateNul10K = append(lateNul10K, []byte("\nNEEDLE after nul\n")...)

	// Text entry larger than maxRetainedScratchBytes (256 KiB) to exercise
	// scratch eviction and reallocation across parallel waves.
	largeText := append(bytes.Repeat([]byte("padding line for large text entry\n"), 9000), []byte("NEEDLE in large text\n")...)

	var entries []zipTestEntry
	for i := range 24 {
		switch i % 4 {
		case 0:
			entries = append(entries, zipTestEntry{
				name: fmt.Sprintf("bin/late_%02d.dat", i),
				data: lateNul10K,
			})
		case 1:
			entries = append(entries, zipTestEntry{
				name: fmt.Sprintf("txt/large_%02d.txt", i),
				data: largeText,
			})
		case 2:
			entries = append(entries, zipTestEntry{
				name: fmt.Sprintf("bin/early_%02d.dat", i),
				data: []byte{0x00, 'N', 'E', 'E', 'D', 'L', 'E', '\n'},
			})
		case 3:
			entries = append(entries, zipTestEntry{
				name: fmt.Sprintf("txt/small_%02d.txt", i),
				data: fmt.Appendf(nil, "NEEDLE small %02d\n", i),
			})
		}
	}
	writeTestZip(t, zipPath, entries)

	for _, includeBinary := range []bool{false, true} {
		label := fmt.Sprintf("includeBinary=%v", includeBinary)
		t.Run(label, func(t *testing.T) {
			jsArgs := fmt.Sprintf(`"parallel_late_nul.zip", "NEEDLE", { includeBinary: %v }`, includeBinary)
			want := sequentialZipGrepRef(t, zipPath, "NEEDLE", "", nil, 200, includeBinary)
			got := runZipGrepJS(t, dir, true, jsArgs)
			assertZipGrepEqual(t, label, got, want)
		})
	}

	// Verify exhausted ledger (remainingReadBytes() == 0) still triggers quota error.
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	defer zr.Close()

	exhausted := newExecLedger()
	if err := exhausted.recordReadBytes(maxReadBytesPerExec); err != nil {
		t.Fatalf("fill ledger: %v", err)
	}
	_, _, _, _, err = grepZipArchive(
		context.Background(),
		exhausted,
		&zr.Reader,
		regexp.MustCompile("NEEDLE"),
		compileGlob("**/*"),
		compileGlobSet(nil),
		200,
		false,
	)
	if err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
		t.Fatalf("expected file read byte quota exceeded error, got %v", err)
	}
}

func BenchmarkZipGrep_MixedBinaryAndText(b *testing.B) {
	dir := b.TempDir()
	zipPath := filepath.Join(dir, "mixed_bench.zip")

	binData := make([]byte, 1<<20) // 1 MiB binary entry
	copy(binData, []byte{0x7f, 'E', 'L', 'F', 0x02, 0x01, 0x01, 0x00})
	for i := 8; i < len(binData); i++ {
		binData[i] = byte((i * 31) & 0xff)
	}

	var textBuilder strings.Builder
	for line := range 256 {
		fmt.Fprintf(&textBuilder, "line_%04d_alpha_beta_gamma_delta_epsilon_zeta_eta_theta_iota\n", line)
	}
	textData := []byte(textBuilder.String())
	textHitData := append([]byte("BENCH_MIXED_NEEDLE\n"), textData...)

	entries := make([]zipTestEntry, 0, 50)
	for i := range 30 {
		entries = append(entries, zipTestEntry{
			name: fmt.Sprintf("lib/native_%02d.so", i),
			data: binData,
		})
	}
	for i := range 20 {
		data := textData
		if i%5 == 0 {
			data = textHitData
		}
		entries = append(entries, zipTestEntry{
			name: fmt.Sprintf("src/module_%02d.txt", i),
			data: data,
		})
	}
	writeTestZip(b, zipPath, entries)

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		b.Fatalf("open zip: %v", err)
	}
	defer zr.Close()

	re := regexp.MustCompile("BENCH_MIXED_NEEDLE")
	includeGlob := compileGlob("**/*")
	ignoreGlobs := compileGlobSet(nil)

	b.ReportAllocs()
	b.ResetTimer()
	var totalLedgerBytes int64
	for i := 0; i < b.N; i++ {
		ledger := newExecLedger()
		hits, _, _, skippedBin, err := grepZipArchive(context.Background(), ledger, &zr.Reader, re, includeGlob, ignoreGlobs, 200, false)
		if err != nil {
			b.Fatalf("grepZipArchive: %v", err)
		}
		if len(hits) != 4 || skippedBin != 30 {
			b.Fatalf("unexpected hits=%d skippedBin=%d", len(hits), skippedBin)
		}
		totalLedgerBytes += ledger.fileReadBytes
	}
	b.ReportMetric(float64(totalLedgerBytes)/float64(b.N), "ledger-B/op")
}

func TestZipGrepNullUndefinedIncludeBinary(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "bin.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "text.txt", data: []byte("NEEDLE text\n")},
		{name: "blob.bin", data: []byte{'b', 0x00, 'N', 'E', 'E', 'D', 'L', 'E'}},
	})

	// null and undefined includeBinary keep default (false), skipping binary entries.
	gotNull := runZipGrepJS(t, ws, true, `"bin.zip", "NEEDLE", { includeBinary: null }`)
	if len(gotNull.Hits) != 1 || gotNull.SkippedBinaryEntries != 1 {
		t.Fatalf("includeBinary:null expected 1 hit and 1 skipped binary, got hits=%d skipped=%d", len(gotNull.Hits), gotNull.SkippedBinaryEntries)
	}

	gotUndef := runZipGrepJS(t, ws, true, `"bin.zip", "NEEDLE", "**/*", { includeBinary: undefined }`)
	if len(gotUndef.Hits) != 1 || gotUndef.SkippedBinaryEntries != 1 {
		t.Fatalf("includeBinary:undefined expected 1 hit and 1 skipped binary, got hits=%d skipped=%d", len(gotUndef.Hits), gotUndef.SkippedBinaryEntries)
	}

	// Explicit includeBinary:true in arg 3 scans binary entries.
	gotTrue := runZipGrepJS(t, ws, true, `"bin.zip", "NEEDLE", "**/*", { includeBinary: true }`)
	if len(gotTrue.Hits) != 2 || gotTrue.SkippedBinaryEntries != 0 {
		t.Fatalf("includeBinary:true expected 2 hits and 0 skipped binary, got hits=%d skipped=%d", len(gotTrue.Hits), gotTrue.SkippedBinaryEntries)
	}
}
