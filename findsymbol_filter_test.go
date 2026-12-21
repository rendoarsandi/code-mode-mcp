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

func TestMayDeclareGoSymbol_Negative(t *testing.T) {
	cases := []struct {
		name   string
		symbol string
		src    string
	}{
		{
			name:   "function body call only",
			symbol: "TargetFn",
			src: `package pkg

func Caller(x int) int {
	if x > 0 {
		return TargetFn(x)
	}
	return 0
}
`,
		},
		{
			name:   "line and block comments",
			symbol: "TargetFn",
			src: `package pkg

// func TargetFn() {}
/*
type TargetFn struct{}
const TargetFn = 1
var TargetFn = 2
*/
func Other() {}
`,
		},
		{
			name:   "interpreted raw and rune literals",
			symbol: "TargetFn",
			src: `package pkg

const s1 = "func TargetFn() {}"
const s2 = ` + "`" + `
func TargetFn() {}
type TargetFn struct{}
` + "`" + `
var escaped = "quote \" func TargetFn() {}"
var r = 'T'
`,
		},
		{
			name:   "struct and interface field bodies",
			symbol: "TargetFn",
			src: `package pkg

type Container struct {
	TargetFn int
	nested   struct {
		TargetFn string
	}
}

type Runner interface {
	TargetFn(x int) error
}
`,
		},
		{
			name:   "package and import aliases",
			symbol: "TargetFn",
			src: `package TargetFn

import (
	TargetFn "example.com/pkg"
)

func Other() {
	TargetFn.Do()
}
`,
		},
		{
			name:   "substring of longer identifier",
			symbol: "Start",
			src: `package pkg

func StartServer() {}
func ReStart() {}
type Starter struct{}
const StartTimeout = 10
var StartCount = 0
`,
		},
		{
			name:   "receiver and parameter types on unrelated method",
			symbol: "Server",
			src: `package pkg

func (s *Server) Handle(arg Server) *Server {
	return s
}
`,
		},
		{
			name:   "grouped struct field only",
			symbol: "TargetField",
			src: `package pkg

type (
	Alpha struct {
		TargetField int
	}
	Beta interface {
		TargetField()
	}
)
`,
		},
		{
			name:   "rune literal with brace inside body",
			symbol: "TargetFn",
			src: `package pkg

func Parse(b byte) bool {
	if b == '}' || b == '{' || b == '"' {
		return TargetFn(b)
	}
	return false
}
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if mayDeclareGoSymbol([]byte(tc.src), []byte(tc.symbol)) {
				t.Fatalf("mayDeclareGoSymbol(%q) = true, want false\nsrc:\n%s", tc.symbol, tc.src)
			}
		})
	}
}

func TestMayDeclareGoSymbol_PositiveAndMalformed(t *testing.T) {
	cases := []struct {
		name   string
		symbol string
		src    string
	}{
		{
			name:   "top-level func",
			symbol: "Start",
			src:    "package pkg\n\nfunc Start() error {\n\treturn nil\n}\n",
		},
		{
			name:   "generic func",
			symbol: "MapSlice",
			src:    "package pkg\n\nfunc MapSlice[T any, U any](in []T, fn func(T) U) []U {\n\treturn nil\n}\n",
		},
		{
			name:   "pointer receiver method",
			symbol: "Start",
			src:    "package pkg\n\nfunc (s *Server) Start() error {\n\treturn nil\n}\n",
		},
		{
			name:   "generic pointer receiver method",
			symbol: "Get",
			src:    "package pkg\n\nfunc (c *Cache[K, V]) Get(k K) (V, bool) {\n\tvar zero V\n\treturn zero, false\n}\n",
		},
		{
			name:   "bodyless external func",
			symbol: "AsmAdd",
			src:    "package pkg\n\nfunc AsmAdd(a, b int) int\n",
		},
		{
			name:   "single type struct",
			symbol: "Server",
			src:    "package pkg\n\ntype Server struct {\n\tAddr string\n}\n",
		},
		{
			name:   "generic type alias",
			symbol: "Pair",
			src:    "package pkg\n\ntype Pair[A, B any] = struct{ First A; Second B }\n",
		},
		{
			name:   "grouped type declarations with struct bodies",
			symbol: "TargetType",
			src: `package pkg

type (
	First struct {
		X int
	}
	Second func()
	TargetType interface {
		Run()
	}
)
`,
		},
		{
			name:   "single const and multi-name const",
			symbol: "SecondConst",
			src:    "package pkg\n\nconst FirstConst, SecondConst = 1, 2\n",
		},
		{
			name:   "grouped const block",
			symbol: "StatusReady",
			src: `package pkg

const (
	StatusInit = iota
	StatusRunning
	StatusReady
)
`,
		},
		{
			name:   "single var and multi-name var",
			symbol: "ErrClosed",
			src:    "package pkg\n\nvar ErrOpen, ErrClosed error\n",
		},
		{
			name:   "grouped var block with func literal and composite literal",
			symbol: "TargetVar",
			src: `package pkg

var (
	first = func() int {
		return 1
	}()
	second = map[string]int{
		"a": 1,
	}
	third, TargetVar = 3, 4
)
`,
		},
		{
			name:   "decl after bodyless func type",
			symbol: "TargetVar",
			src: `package pkg

type Handler func()
var TargetVar = 1
`,
		},
		{
			name:   "unicode identifier",
			symbol: "Café",
			src:    "package pkg\n\nfunc Café() int { return 1 }\n",
		},
		{
			name:   "malformed unclosed block comment",
			symbol: "TargetFn",
			src:    "package pkg\n\n/* unclosed comment\nfunc Other() { TargetFn() }\n",
		},
		{
			name:   "malformed unclosed interpreted string",
			symbol: "TargetFn",
			src:    "package pkg\n\nvar s = \"unclosed\nfunc Other() { TargetFn() }\n",
		},
		{
			name:   "malformed unclosed raw string",
			symbol: "TargetFn",
			src:    "package pkg\n\nvar s = `unclosed\nfunc Other() { TargetFn() }\n",
		},
		{
			name:   "malformed unclosed rune literal",
			symbol: "TargetFn",
			src:    "package pkg\n\nvar r = 'a\nfunc Other() { TargetFn() }\n",
		},
		{
			name:   "malformed extra closing brace before occurrence",
			symbol: "TargetFn",
			src:    "package pkg\n\nfunc Broken() {\n}}\nfunc Other() {\n\tTargetFn()\n}\n",
		},
		{
			name:   "malformed extra closing paren before occurrence",
			symbol: "TargetFn",
			src:    "package pkg\n\nfunc Broken(a int)) {\n}\nfunc Other() {\n\tTargetFn()\n}\n",
		},
		{
			name:   "multi-line block comment with // closing before decl",
			symbol: "TargetFn",
			src:    "package pkg\n\n/*\n// */ func TargetFn() {}\n",
		},
		{
			name:   "multi-line block comment with quote closing before decl",
			symbol: "TargetFn",
			src:    "package pkg\n\n/*\n\" */ func TargetFn() {}\n",
		},
		{
			name:   "multi-line block comment with return closing before decl",
			symbol: "TargetFn",
			src:    "package pkg\n\n/*\nreturn */ func TargetFn() {}\n",
		},
		{
			name:   "multi-line raw string with // closing before decl",
			symbol: "TargetFn",
			src:    "package pkg\n\nvar s = `\n// ` ; func TargetFn() {}\n",
		},
		{
			name:   "multi-line raw string with quote closing before decl",
			symbol: "TargetFn",
			src:    "package pkg\n\nvar s = `\n\" ` ; func TargetFn() {}\n",
		},
		{
			name:   "same-line semicolon after assignment before decl",
			symbol: "TargetFn",
			src:    "package pkg\n\nvar a = 1; var TargetFn = 2\n",
		},
		{
			name:   "same-line grouped const after semicolon",
			symbol: "TargetFn",
			src:    "package pkg\n\nconst ( a = 1; TargetFn = 2 )\n",
		},
		{
			name:   "same-line grouped type after semicolon",
			symbol: "TargetFn",
			src:    "package pkg\n\ntype ( A = int; TargetFn struct{} )\n",
		},
		{
			name:   "unicode identifier ending in keyword before multi-name var",
			symbol: "TargetFn",
			src:    "package pkg\n\nvar αif, TargetFn = 1, 2\n",
		},
		{
			name:   "func keyword on previous line",
			symbol: "TargetFn",
			src:    "package pkg\n\nfunc\n\tTargetFn() {}\n",
		},
		{
			name:   "multi-name var split across lines",
			symbol: "TargetFn",
			src:    "package pkg\n\nvar a,\n\tTargetFn = 1, 2\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !mayDeclareGoSymbol([]byte(tc.src), []byte(tc.symbol)) {
				t.Fatalf("mayDeclareGoSymbol(%q) = false, want true\nsrc:\n%s", tc.symbol, tc.src)
			}
		})
	}
}

func TestMayDeclareGoSymbol_UTF8AndUnclosedEdgeCases(t *testing.T) {
	cases := []struct {
		name   string
		symbol string
		src    []byte
		want   bool
	}{
		{
			name:   "utf8 non-ascii start declaration",
			symbol: "αβγ",
			src:    []byte("package pkg\n\nfunc αβγ() int { return 1 }\n"),
			want:   true,
		},
		{
			name:   "utf8 non-ascii start prefix non-match",
			symbol: "αβ",
			src:    []byte("package pkg\n\nfunc αβγ() int { return 1 }\n"),
			want:   false,
		},
		{
			name:   "utf8 ascii start with non-ascii continuation",
			symbol: "fooÉ1",
			src:    []byte("package pkg\n\nvar fooÉ1 = 42\n"),
			want:   true,
		},
		{
			name:   "utf8 decoy inside body skipped",
			symbol: "αβγ",
			src:    []byte("package pkg\n\nfunc Caller() int {\n\t// αβγ\n\treturn αβγ() + Café()\n}\n"),
			want:   false,
		},
		{
			name:   "invalid utf8 bytes at top level and inside body",
			symbol: "TargetFn",
			src:    []byte("package pkg\n\n\xff func Caller() {\n\t_ = \"\x80\"\n\tTargetFn()\n}\n"),
			want:   false,
		},
		{
			name:   "unclosed block comment strictly after last occurrence",
			symbol: "TargetFn",
			src:    []byte("package pkg\n\nfunc Caller() { TargetFn() }\n/*"),
			want:   false,
		},
		{
			name:   "malformed slash-star-slash strictly after last occurrence",
			symbol: "TargetFn",
			src:    []byte("package pkg\n\nfunc Caller() { TargetFn() }\n/*/"),
			want:   false,
		},
		{
			name:   "empty block comment inside body",
			symbol: "TargetFn",
			src:    []byte("package pkg\n\nfunc Caller() {\n\t/**/ TargetFn()\n}\n"),
			want:   false,
		},
		{
			name:   "line comment at EOF without trailing newline",
			symbol: "TargetFn",
			src:    []byte("package pkg\n\nfunc Caller() { TargetFn() }\n// TargetFn"),
			want:   false,
		},
		{
			name:   "unclosed raw string strictly after last occurrence",
			symbol: "TargetFn",
			src:    []byte("package pkg\n\nfunc Caller() { TargetFn() }\n`"),
			want:   false,
		},
		{
			name:   "raw string with braces and empty raw string inside body",
			symbol: "TargetFn",
			src:    []byte("package pkg\n\nfunc Caller() string {\n\t_ = ``\n\ts := `} func TargetFn() {`\n\treturn s\n}\n"),
			want:   false,
		},
		{
			name:   "unclosed quoted string with trailing backslash strictly after last occurrence",
			symbol: "TargetFn",
			src:    []byte("package pkg\n\nfunc Caller() { TargetFn() }\nvar s = \"abc\\"),
			want:   false,
		},
		{
			name:   "trailing unbalanced brace strictly after last occurrence",
			symbol: "TargetFn",
			src:    []byte("package pkg\n\nfunc Broken() {\n\tTargetFn()\n"),
			want:   false,
		},
		{
			name:   "trailing extra closing brace strictly after last occurrence",
			symbol: "TargetFn",
			src:    []byte("package pkg\n\nfunc Broken() {\n\tTargetFn()\n}}\n"),
			want:   false,
		},
		{
			name:   "trailing unclosed paren strictly after last occurrence",
			symbol: "TargetFn",
			src:    []byte("package pkg\n\nfunc Broken(a int {\n\tTargetFn()\n}\n"),
			want:   false,
		},
		{
			name:   "unclosed slash-star-slash before occurrence",
			symbol: "TargetFn",
			src:    []byte("package pkg\n\n/*/\nfunc Caller() { TargetFn() }\n"),
			want:   true,
		},
		{
			name:   "escaped quotes and division operator inside body",
			symbol: "TargetFn",
			src:    []byte("package pkg\n\nfunc Caller(a, b int) int {\n\t_ = \"escaped \\\"}\\\" quote\"\n\treturn a / b + TargetFn()\n}\n"),
			want:   false,
		},
		{
			name:   "selector and statement prefixes rejected locally",
			symbol: "TargetFn",
			src: []byte(`package pkg

func Caller(x int) int {
	pkg.TargetFn()
	_ = s . TargetFn
	go TargetFn()
	defer TargetFn()
	if TargetFn(x) > 0 {
		for range TargetFn() {
		}
	}
	switch x {
	case TargetFn:
		return TargetFn(x)
	}
	y := TargetFn(x)
	y += TargetFn(y)
	return y
}
type Alias = TargetFn
var Val = TargetFn
`),
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mayDeclareGoSymbol(tc.src, []byte(tc.symbol))
			if got != tc.want {
				t.Fatalf("mayDeclareGoSymbol(%q) = %v, want %v\nsrc:\n%s", tc.symbol, got, tc.want, tc.src)
			}
		})
	}
}

func TestMayDeclareGoSymbol_DifferentialCorpus(t *testing.T) {
	checkSource := func(t *testing.T, label string, data []byte) {
		t.Helper()
		syms, ok := extractGoSymbols(label, string(data))
		if !ok {
			return
		}
		for _, sym := range syms {
			if sym.Name == "" || sym.Name == "_" {
				continue
			}
			base := []byte(sym.Name)
			if !mayDeclareGoSymbol(data, base) {
				t.Errorf("%s: false negative in mayDeclareGoSymbol for %s %q (line %d)", label, sym.Kind, sym.Name, sym.Line)
			}
			firstIdx := bytes.Index(data, base)
			if firstIdx < 0 || !mayDeclareGoSymbolFrom(data, base, firstIdx) {
				t.Errorf("%s: false negative in mayDeclareGoSymbolFrom for %s %q (line %d, firstIdx=%d)", label, sym.Kind, sym.Name, sym.Line, firstIdx)
			}
		}
	}

	// 1. Differential check across every .go file in the repository.
	var checkedFiles int
	err := filepath.WalkDir(".", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.EqualFold(filepath.Ext(path), ".go") {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		checkedFiles++
		checkSource(t, path, data)
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo go files: %v", err)
	}
	if checkedFiles == 0 {
		t.Fatalf("expected to check at least one .go file in repository")
	}

	// 2. Edge-case fixtures covering comments, raw strings, struct fields,
	// grouped blocks, generic receivers, bodyless external funcs, multi-name
	// const/var specs, and UTF-8 identifiers.
	fixtures := map[string]string{
		"edge_all.go": `package edge

// Comment mentioning TargetFunc, TargetMethod, TargetType, TargetConst, TargetVar, Café
/*
multi-line comment with // and " and return
*/ func TargetFunc[T any](x T) T { return x }

type Box[K comparable, V any] struct {
	TargetMethod int
	TargetType   string
	nested       struct {
		TargetConst int
	}
}

func (b *Box[K, V]) TargetMethod(k K) (v V) { return v }

func BodylessExternal(a, b int) int

type (
	AliasOne = int; TargetType struct {
		Field int
	}
	Handler func()
)

const (
	FirstConst, TargetConst = 1, 2
	// comment inside const block
	ThirdConst = iota
)

var (
	raw = ` + "`" + `
// fake comment inside raw string
return
` + "`" + ` ; TargetVar = func() int { return 1 }()
	a, MultiVar = 1, 2
)

func Café() int { return 1 }
var αβγ = "hello"
`,
	}
	for name, src := range fixtures {
		checkSource(t, name, []byte(src))
	}
}

func buildGoDecoyCallerFile(fileIdx int, symbol string, targetBytes int) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "package callers\n\n// Decoy caller file %d referencing %s.\n", fileIdx, symbol)
	fmt.Fprintf(&b, "type DecoyState%d struct {\n\t%s int\n\tLabel string\n}\n\n", fileIdx, symbol)
	for fnIdx := 0; b.Len() < targetBytes; fnIdx++ {
		fmt.Fprintf(&b, "func DecoyCaller_%03d_%03d(n int) int {\n", fileIdx, fnIdx)
		fmt.Fprintf(&b, "\t// Call %s inside body\n", symbol)
		fmt.Fprintf(&b, "\tmsg := \"calling %s\"\n", symbol)
		fmt.Fprintf(&b, "\tacc := len(msg) + n\n")
		fmt.Fprintf(&b, "\tif acc > 0 {\n\t\tacc += %s(acc)\n\t}\n", symbol)
		fmt.Fprintf(&b, "\treturn acc\n}\n\n")
	}
	return []byte(b.String())
}

var mayDeclareGoSymbolSink bool

func TestMayDeclareGoSymbol_ZeroAllocs(t *testing.T) {
	data := buildGoDecoyCallerFile(0, "TargetSymbol", 48*1024)
	base := []byte("TargetSymbol")

	if mayDeclareGoSymbol(data, base) {
		t.Fatalf("expected mayDeclareGoSymbol to return false on decoy caller file")
	}
	allocs := testing.AllocsPerRun(50, func() {
		mayDeclareGoSymbolSink = mayDeclareGoSymbol(data, base)
	})
	if allocs != 0 {
		t.Fatalf("mayDeclareGoSymbol allocated %.2f times/op, want 0", allocs)
	}
}

func makeGoDecoyRepo(tb testing.TB, numDecoys int, decoySize int) string {
	tb.Helper()
	dir := tb.TempDir()
	pkgDir := filepath.Join(dir, "callers")
	if err := os.MkdirAll(pkgDir, 0755); err != nil {
		tb.Fatalf("mkdir %s: %v", pkgDir, err)
	}
	for i := range numDecoys {
		p := filepath.Join(pkgDir, fmt.Sprintf("caller_%04d.go", i))
		data := buildGoDecoyCallerFile(i, "TargetSymbol", decoySize)
		if err := os.WriteFile(p, data, 0644); err != nil {
			tb.Fatalf("write %s: %v", p, err)
		}
	}
	declSrc := `package callers

type Engine struct{}

func TargetSymbol(n int) int {
	return n + 1
}

func (e *Engine) TargetSymbol(n int) int {
	return n + 2
}
`
	if err := os.WriteFile(filepath.Join(pkgDir, "zzz_decl.go"), []byte(declSrc), 0644); err != nil {
		tb.Fatalf("write zzz_decl.go: %v", err)
	}
	return dir
}

func TestFindSymbol_GoPrefilterSkipsCallerAST(t *testing.T) {
	dir := makeGoDecoyRepo(t, 60, 48*1024)

	// Verify exact symbol output for bare and receiver-qualified queries.
	res := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: `
			var bare = fs.findSymbol("TargetSymbol", "**/*.go");
			var recv = fs.findSymbol("(*Engine).TargetSymbol", "**/*.go", { includeText: true });
			({
				bare: bare,
				recv: recv
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	raw, err := json.Marshal(res.Result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var got struct {
		Bare []struct {
			File     string `json:"file"`
			Name     string `json:"name"`
			Kind     string `json:"kind"`
			Receiver string `json:"receiver"`
			Line     int    `json:"line"`
			EndLine  int    `json:"endLine"`
		} `json:"bare"`
		Recv []struct {
			File     string `json:"file"`
			Name     string `json:"name"`
			Kind     string `json:"kind"`
			Receiver string `json:"receiver"`
			Line     int    `json:"line"`
			EndLine  int    `json:"endLine"`
			Text     string `json:"text"`
		} `json:"recv"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if len(got.Bare) != 2 {
		t.Fatalf("bare findSymbol len = %d, want 2: %+v", len(got.Bare), got.Bare)
	}
	if got.Bare[0].File != "callers/zzz_decl.go" || got.Bare[0].Kind != "func" || got.Bare[0].Line != 5 || got.Bare[0].EndLine != 7 {
		t.Fatalf("unexpected bare[0]: %+v", got.Bare[0])
	}
	if got.Bare[1].File != "callers/zzz_decl.go" || got.Bare[1].Kind != "method" || got.Bare[1].Receiver != "*Engine" || got.Bare[1].Line != 9 || got.Bare[1].EndLine != 11 {
		t.Fatalf("unexpected bare[1]: %+v", got.Bare[1])
	}
	if len(got.Recv) != 1 || got.Recv[0].File != "callers/zzz_decl.go" || got.Recv[0].Receiver != "*Engine" || !strings.Contains(got.Recv[0].Text, "return n + 2") {
		t.Fatalf("unexpected recv result: %+v", got.Recv)
	}

	// Regression guard: without the Go top-level prefilter, 60 x 48 KiB caller files
	// parse ~60 full Go ASTs and allocate ~38 MiB/op. With the prefilter, only the
	// 1 declaring file is parsed, keeping allocations well under 8 MiB/op.
	bm := testing.Benchmark(func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			r := runCodeExec(ExecRequest{
				Cwd:      dir,
				ReadOnly: true,
				Code:     `fs.findSymbol("TargetSymbol", "**/*.go");`,
			})
			if r.Error != "" {
				b.Fatalf("findSymbol error: %s", r.Error)
			}
		}
	})
	const maxBytesPerOp = 8 << 20 // 8 MiB (vs ~38 MiB unprefiltered)
	if bm.AllocedBytesPerOp() > maxBytesPerOp {
		t.Fatalf("fs.findSymbol allocated %d bytes/op across 60 decoy Go caller files (limit %d); prefilter may be bypassed", bm.AllocedBytesPerOp(), maxBytesPerOp)
	}
}

func BenchmarkFindSymbol_GoDecoys(b *testing.B) {
	b.Run("200Decoys_48KiB", func(b *testing.B) {
		dir := makeGoDecoyRepo(b, 200, 48*1024)
		benchSearchCode(b, dir, `fs.findSymbol("TargetSymbol", "**/*.go");`)
	})
	b.Run("200Decoys_NoMatchBaseline", func(b *testing.B) {
		dir := makeGoDecoyRepo(b, 200, 48*1024)
		benchSearchCode(b, dir, `fs.findSymbol("NoSuchSymbolXYZ", "**/*.go");`)
	})
	b.Run("400Decoys_48KiB", func(b *testing.B) {
		dir := makeGoDecoyRepo(b, 400, 48*1024)
		benchSearchCode(b, dir, `fs.findSymbol("TargetSymbol", "**/*.go");`)
	})
}
