package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWalkEntriesFiltered_LiteralAndWildcard(t *testing.T) {
	dir := t.TempDir()
	subDir := filepath.Join(dir, "sub")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}

	files := map[string]string{
		"a.json":    `{"name":"Start"}`,
		"b.md":      "# Start\n",
		"c.go":      "package main\nfunc Start() {}\n",
		"sub/d.ts":  "export function Start() {}\n",
		"sub/e.txt": "Start\n",
	}
	for rel, content := range files {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte(content), 0644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	createSymlinkOrSkip(t, filepath.Join(dir, "a.json"), filepath.Join(dir, "link.json"))
	createSymlinkOrSkip(t, filepath.Join(dir, "c.go"), filepath.Join(dir, "link.go"))
	createSymlinkOrSkip(t, filepath.Join(dir, "missing.json"), filepath.Join(dir, "dangling.json"))

	sb := &sandbox{ctx: context.Background(), root: dir}

	// Filtered wildcard walk with maxFiles=2 must skip non-code files before counting toward maxFiles.
	entries, truncated, err := sb.walkEntriesFiltered("**/*", 2, nil, supportsSymbolExtraction)
	if err != nil {
		t.Fatalf("walkEntriesFiltered wildcard error: %v", err)
	}
	if !truncated {
		t.Fatalf("expected truncated=true with 3 supported code files and maxFiles=2")
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d: %+v", len(entries), entries)
	}
	for _, e := range entries {
		if !supportsSymbolExtraction(e.rel) {
			t.Fatalf("walkEntriesFiltered returned unsupported file %q", e.rel)
		}
	}

	// Literal fast path must apply allow before symlink resolution or returning the entry.
	for _, disallowed := range []string{"a.json", "b.md", "link.json", "dangling.json"} {
		got, trunc, err := sb.walkEntriesFiltered(disallowed, 10, nil, supportsSymbolExtraction)
		if err != nil {
			t.Fatalf("walkEntriesFiltered(%q) error: %v", disallowed, err)
		}
		if trunc || len(got) != 0 {
			t.Fatalf("walkEntriesFiltered(%q) = (%+v, %v), want empty", disallowed, got, trunc)
		}
	}
	for _, allowed := range []string{"c.go", "link.go", "sub/d.ts"} {
		got, trunc, err := sb.walkEntriesFiltered(allowed, 10, nil, supportsSymbolExtraction)
		if err != nil {
			t.Fatalf("walkEntriesFiltered(%q) error: %v", allowed, err)
		}
		if trunc || len(got) != 1 || got[0].rel != allowed {
			t.Fatalf("walkEntriesFiltered(%q) = (%+v, %v), want [%s]", allowed, got, trunc, allowed)
		}
	}

	// Unfiltered walkEntries (allow == nil) must continue returning non-code files as before.
	allEntries, _, err := sb.walkEntries("**/*", 100, nil)
	if err != nil {
		t.Fatalf("walkEntries error: %v", err)
	}
	seen := make(map[string]bool, len(allEntries))
	for _, e := range allEntries {
		seen[e.rel] = true
	}
	for _, want := range []string{"a.json", "b.md", "c.go", "link.json", "link.go", "sub/d.ts", "sub/e.txt"} {
		if !seen[want] {
			t.Fatalf("walkEntries missing %q, got %v", want, seen)
		}
	}
}

func TestFindSymbol_SkipsNonCodeReadQuota(t *testing.T) {
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "pkg")
	zzzDir := filepath.Join(dir, "zzz")
	for _, d := range []string{pkgDir, zzzDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// Create 45 x 1,638,400-byte (~1.5625 MiB) non-code files = 70.3125 MiB (> 64 MiB read quota).
	// Each file is < 2 MiB (maxScanFileBytes) and contains "Start" so an unfiltered scan would
	// read them and exhaust the 64 MiB read quota before reaching zzz/server.go.
	const nonCodeFileSize = 1638400
	nonCodePayload := bytes.Repeat([]byte(`{"symbol":"Start","pad":"0123456789abcdef"}`+"\n"), nonCodeFileSize/44+1)[:nonCodeFileSize]
	for i := range 45 {
		name := fmt.Sprintf("a_fixture_%02d.json", i)
		if err := os.WriteFile(filepath.Join(dir, name), nonCodePayload, 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "fixture.json"), nonCodePayload[:65536], 0644); err != nil {
		t.Fatalf("write pkg/fixture.json: %v", err)
	}

	pkgGo := "package pkg\n\nfunc Start() error { return nil }\n"
	zzzGo := "package zzz\n\nfunc Start() error { return nil }\n"
	if err := os.WriteFile(filepath.Join(pkgDir, "service.go"), []byte(pkgGo), 0644); err != nil {
		t.Fatalf("write pkg/service.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(zzzDir, "server.go"), []byte(zzzGo), 0644); err != nil {
		t.Fatalf("write zzz/server.go: %v", err)
	}

	// Verify via runCodeExec that default, scoped, and literal non-code findSymbol calls
	// all succeed without exhausting the 64 MiB read quota.
	for _, readOnly := range []bool{true, false} {
		res := runCodeExec(ExecRequest{
			Cwd:      dir,
			ReadOnly: readOnly,
			Code: `
				var defHits = fs.findSymbol("Start");
				var scopedHits = fs.findSymbol("Start", "pkg/**/*");
				var literalNonCode = fs.findSymbol("Start", "a_fixture_00.json");
				var afterRead = fs.read("zzz/server.go");
				({
					defFiles: defHits.map(function(h) { return h.file; }),
					scopedFiles: scopedHits.map(function(h) { return h.file; }),
					literalNonCodeLen: literalNonCode.length,
					afterReadHasStart: afterRead.indexOf("func Start()") >= 0
				});
			`,
		})
		if res.Error != "" {
			t.Fatalf("readOnly=%v unexpected error: %s", readOnly, res.Error)
		}
		raw, err := json.Marshal(res.Result)
		if err != nil {
			t.Fatalf("marshal result: %v", err)
		}
		var got struct {
			DefFiles          []string `json:"defFiles"`
			ScopedFiles       []string `json:"scopedFiles"`
			LiteralNonCodeLen int      `json:"literalNonCodeLen"`
			AfterReadHasStart bool     `json:"afterReadHasStart"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal result: %v", err)
		}
		if strings.Join(got.DefFiles, ",") != "pkg/service.go,zzz/server.go" {
			t.Fatalf("readOnly=%v default findSymbol files = %v, want [pkg/service.go zzz/server.go]", readOnly, got.DefFiles)
		}
		if strings.Join(got.ScopedFiles, ",") != "pkg/service.go" {
			t.Fatalf("readOnly=%v scoped findSymbol files = %v, want [pkg/service.go]", readOnly, got.ScopedFiles)
		}
		if got.LiteralNonCodeLen != 0 {
			t.Fatalf("readOnly=%v literal non-code findSymbol len = %d, want 0", readOnly, got.LiteralNonCodeLen)
		}
		if !got.AfterReadHasStart {
			t.Fatalf("readOnly=%v subsequent fs.read failed after findSymbol", readOnly)
		}
	}

	// Verify exact read quota charged when walking with supportsSymbolExtraction:
	// only the two Go files should be read (0 bytes of non-code files).
	ledger := newExecLedger()
	sb := &sandbox{
		ctx:             context.Background(),
		root:            dir,
		realRoot:        dir,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          ledger,
	}
	entries, _, err := sb.walkEntriesFiltered("**/*", 2000, nil, supportsSymbolExtraction)
	if err != nil {
		t.Fatalf("walkEntriesFiltered error: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 code entries, got %d: %+v", len(entries), entries)
	}
	var matched int
	sb.scanEntriesParallel(entries, 20, func(idx int, rel string, data []byte) int {
		syms := extractSymbols(rel, string(data))
		for _, sym := range syms {
			if matchesSymbolQuery(sym, "Start") {
				matched++
				return 1
			}
		}
		return 0
	})
	if matched != 2 {
		t.Fatalf("expected 2 symbol matches, got %d", matched)
	}
	charged := int64(maxReadBytesPerExec) - ledger.remainingReadBytes()
	wantCharged := int64(len(pkgGo) + len(zzzGo))
	if charged != wantCharged {
		t.Fatalf("read quota charged = %d bytes, want exact Go bytes %d", charged, wantCharged)
	}
	if charged >= 1<<20 {
		t.Fatalf("read quota charged = %d bytes, want < 1 MiB", charged)
	}
}

func TestFindSymbol_SkipsOver2000NonCodeFiles(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "a_assets")
	codeDir := filepath.Join(dir, "zzz")
	for _, d := range []string{dataDir, codeDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// 2,100 non-code files sorting alphabetically before zzz/server.go.
	// Without walk-time filtering, the 2,000-file walk cap truncates before reaching zzz/server.go.
	payload := []byte(`{"name":"Start"}`)
	for i := range 2100 {
		name := fmt.Sprintf("asset_%04d.json", i)
		if err := os.WriteFile(filepath.Join(dataDir, name), payload, 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	goSrc := "package zzz\n\nfunc Start() int { return 1 }\n"
	if err := os.WriteFile(filepath.Join(codeDir, "server.go"), []byte(goSrc), 0644); err != nil {
		t.Fatalf("write zzz/server.go: %v", err)
	}

	res := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `fs.findSymbol("Start").map(function(h) { return h.file; });`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	raw, err := json.Marshal(res.Result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var files []string
	if err := json.Unmarshal(raw, &files); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if len(files) != 1 || files[0] != "zzz/server.go" {
		t.Fatalf("findSymbol after 2,100 non-code files = %v, want [zzz/server.go]", files)
	}
}

var extractSymbolsBenchSink []symbolInfo

func TestExtractSymbols_NonCodeZeroAllocs(t *testing.T) {
	payload := strings.Repeat("{\"fn\": \"func Start() {}\"}\n", 2048)
	for _, rel := range []string{"package-lock.json", "README.md", "notes.txt", "config.yaml", "data.csv"} {
		if syms := extractSymbols(rel, payload); syms != nil {
			t.Fatalf("extractSymbols(%q) = %+v, want nil", rel, syms)
		}
		allocs := testing.AllocsPerRun(100, func() {
			extractSymbolsBenchSink = extractSymbols(rel, payload)
		})
		if allocs != 0 {
			t.Fatalf("extractSymbols(%q) allocated %.2f times/op, want 0", rel, allocs)
		}
	}
}

func BenchmarkExtractSymbols_NonCode1MiB(b *testing.B) {
	line := `{"symbol":"Start","body":"func Start() { return nil }","pad":"0123456789abcdef"}` + "\n"
	payload := strings.Repeat(line, (1<<20)/len(line)+1)[:1<<20]

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		extractSymbolsBenchSink = extractSymbols("package-lock.json", payload)
	}
}

func makeMixedRepo24MiB(tb testing.TB) (string, int64) {
	tb.Helper()
	dir := tb.TempDir()
	fixturesDir := filepath.Join(dir, "a_fixtures")
	codeDir := filepath.Join(dir, "pkg")
	for _, d := range []string{fixturesDir, codeDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			tb.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// 16 x 1.5 MiB = 24 MiB of non-code JSON fixtures containing "Start".
	const fixtureSize = 1536 * 1024
	fixturePayload := bytes.Repeat([]byte(`{"symbol":"Start","value":"0123456789abcdef"}`+"\n"), fixtureSize/46+1)[:fixtureSize]
	for i := range 16 {
		p := filepath.Join(fixturesDir, fmt.Sprintf("fixture_%02d.json", i))
		if err := os.WriteFile(p, fixturePayload, 0644); err != nil {
			tb.Fatalf("write fixture %d: %v", i, err)
		}
	}

	// ~15 KiB of Go source files.
	var goBytes int64
	pad := strings.Repeat("// padding comment line for realistic Go file size\n", 28)
	for i := range 10 {
		var src string
		if i == 9 {
			src = fmt.Sprintf("package pkg\n\n%s\nfunc Start() error {\n\treturn nil\n}\n", pad)
		} else {
			src = fmt.Sprintf("package pkg\n\n%s\nfunc Helper%02d() int {\n\treturn %d\n}\n", pad, i, i)
		}
		p := filepath.Join(codeDir, fmt.Sprintf("file_%02d.go", i))
		if err := os.WriteFile(p, []byte(src), 0644); err != nil {
			tb.Fatalf("write go file %d: %v", i, err)
		}
		goBytes += int64(len(src))
	}
	return dir, goBytes
}

func BenchmarkFindSymbol_MixedRepo24MiB(b *testing.B) {
	dir, _ := makeMixedRepo24MiB(b)

	b.Run("Default", func(b *testing.B) {
		benchSearchCode(b, dir, `fs.findSymbol("Start");`)
	})
	b.Run("GoGlob", func(b *testing.B) {
		benchSearchCode(b, dir, `fs.findSymbol("Start", "**/*.go");`)
	})
}
