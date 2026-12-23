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
			name:   "multi-line receiver closing line",
			symbol: "Start",
			src:    "package pkg\n\nfunc (\n\ts *Server,\n) Start() error {\n\treturn nil\n}\n",
		},
		{
			name:   "multi-line func keyword continuation",
			symbol: "Start",
			src:    "package pkg\n\nfunc\nStart() error {\n\treturn nil\n}\n",
		},
		{
			name:   "multi-line var comma continuation",
			symbol: "TargetVar",
			src:    "package pkg\n\nvar first,\n\tTargetVar = 1, 2\n",
		},
		{
			name:   "inline block comments around func and name",
			symbol: "Start",
			src:    "package pkg\n\n/* lead */ func /* mid */ (s *Server) /* after */ Start() {}\n",
		},
		{
			name:   "declaration after multi-line block comment closing on same line",
			symbol: "Start",
			src:    "package pkg\n\n/*\nmulti-line\n*/ func Start() {}\n",
		},
		{
			name:   "semicolon-separated top-level declarations",
			symbol: "Start",
			src:    "package pkg; func Other() {}; func Start() {}\n",
		},
		{
			name:   "semicolon-separated var declarations on one line",
			symbol: "TargetVar",
			src:    "package pkg\n\nvar a = 1; var TargetVar = 2\n",
		},
		{
			name:   "single-line grouped const with semicolon",
			symbol: "TargetConst",
			src:    "package pkg\n\nconst ( First = 1; TargetConst = 2 )\n",
		},
		{
			name:   "malformed unclosed block comment before declaration candidate",
			symbol: "TargetFn",
			src:    "package pkg\n\n/* unclosed comment\nfunc TargetFn() {}\n",
		},
		{
			name:   "malformed unclosed raw string before declaration candidate",
			symbol: "TargetFn",
			src:    "package pkg\n\nvar s = `unclosed\nfunc TargetFn() {}\n",
		},
		{
			name:   "malformed unclosed inline comment on func header",
			symbol: "TargetFn",
			src:    "package pkg\n\nfunc /* unclosed TargetFn() {}\n",
		},
		{
			name:   "func newline receiver method",
			symbol: "TargetMethod",
			src:    "package pkg\n\ntype T struct{}\n\nfunc\n(r *T) TargetMethod() {}\n",
		},
		{
			name:   "leading block comment before grouped const",
			symbol: "TargetConst",
			src:    "package pkg\n\n/* doc */ const (\n\tTargetConst = 1\n)\n",
		},
		{
			name:   "leading block comment before func newline name",
			symbol: "TargetFn",
			src:    "package pkg\n\n/* doc */ func\nTargetFn() {}\n",
		},
		{
			name:   "return closing brace semicolon var decl",
			symbol: "TargetVar",
			src:    "package pkg\n\nfunc Foo() {\n\treturn }; var TargetVar = 1\n",
		},
		{
			name:   "package semicolon grouped const",
			symbol: "TargetConst",
			src:    "package pkg; const (\n\tTargetConst = 1\n)\n",
		},
		{
			name:   "func semicolon grouped var",
			symbol: "TargetVar",
			src:    "package pkg\n\nfunc f() {}; var (\n\tTargetVar = 1\n)\n",
		},
		{
			name:   "multiline block comment closing after double slash",
			symbol: "TargetFn",
			src:    "package pkg\n\n/*\n// */ func TargetFn() {}\n",
		},
		{
			name:   "multiline block comment closing after text",
			symbol: "TargetFn",
			src:    "package pkg\n\n/*\n   end of comment */ func TargetFn() {}\n",
		},
		{
			name:   "multiline receiver closing after receiver type on same line",
			symbol: "TargetMethod",
			src:    "package pkg\n\ntype T struct{}\n\nfunc (\n\tr *T) TargetMethod() {}\n",
		},
		{
			name:   "return closing brace semicolon grouped var",
			symbol: "TargetVar",
			src:    "package pkg\n\nfunc f() {\n\treturn }; var (\n\tTargetVar = 1\n)\n",
		},
		{
			name:   "return closing brace semicolon multiline var",
			symbol: "TargetVar",
			src:    "package pkg\n\nfunc f() {\n\treturn }; var\nTargetVar = 1\n",
		},
		{
			name:   "const newline parenthesized single-line spec",
			symbol: "TargetConst",
			src:    "package pkg\n\nconst\n(TargetConst = 1)\n",
		},
		{
			name:   "package semicolon multiline func",
			symbol: "TargetFn",
			src:    "package pkg; func\nTargetFn() {}\n",
		},
		{
			name:   "nested slash-star inside inline comment before const group",
			symbol: "TargetConst",
			src:    "package pkg\n\nconst /* a /* b */ (\n\tTargetConst = 1\n)\n",
		},
		{
			name:   "short var decl with comma then closing brace semicolon var decl",
			symbol: "TargetVar",
			src:    "package pkg\n\nfunc f() {\n\tTargetVar, b := 1, 2; _ = b }; var TargetVar = 3\n",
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
			name:   "utf8 non-ascii start suffix non-match",
			symbol: "βγ",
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
			name:   "unclosed block comment at EOF after call-only function",
			symbol: "TargetFn",
			src:    []byte("package pkg\n\nfunc Caller() { TargetFn() }\n/*"),
			want:   false,
		},
		{
			name:   "malformed slash-star-slash at EOF after call-only function",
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
			name:   "unclosed raw string at EOF after call-only function",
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
			name:   "unclosed quoted string with trailing backslash at EOF after call-only function",
			symbol: "TargetFn",
			src:    []byte("package pkg\n\nfunc Caller() { TargetFn() }\nvar s = \"abc\\"),
			want:   false,
		},
		{
			name:   "escaped quotes and division operator inside body",
			symbol: "TargetFn",
			src:    []byte("package pkg\n\nfunc Caller(a, b int) int {\n\t_ = \"escaped \\\"}\\\" quote\"\n\treturn a / b + TargetFn()\n}\n"),
			want:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mayDeclareGoSymbol(tc.src, []byte(tc.symbol))
			if got != tc.want {
				t.Fatalf("mayDeclareGoSymbol(%q) = %v, want %v\nsrc:\n%s", tc.symbol, got, tc.want, tc.src)
			}
			// Zero-false-negative invariant: if extractSymbols finds tc.symbol, mayDeclareGoSymbol must return true.
			for _, s := range extractSymbols("edge.go", string(tc.src)) {
				if matchesSymbolQuery(s, tc.symbol) && !got {
					t.Fatalf("FALSE NEGATIVE: extractSymbols found %q, but mayDeclareGoSymbol returned false", tc.symbol)
				}
			}
		})
	}
}

func TestMayDeclareGoSymbol_ZeroFalseNegativesProperty(t *testing.T) {
	// Synthetic corpus covering all Go top-level declaration forms and tricky formatting.
	var largeConst strings.Builder
	largeConst.WriteString("package prop\n\nconst (\n")
	for i := range 200 {
		fmt.Fprintf(&largeConst, "\tConstItem%03d = %d\n", i, i)
	}
	largeConst.WriteString(")\n")

	synthetic := map[string]string{
		"funcs_and_receivers.go": `package prop

type Box[K comparable, V any] struct{ m map[K]V }

func TopFunc(a int) int { return a }
func GenericFunc[T any](v T) T { return v }
func (b Box[K, V]) ValMethod(k K) V { return b.m[k] }
func (b *Box[K, V]) PtrMethod(k K, v V) { b.m[k] = v }
func (*Box[K, V]) UnnamedRecv() {}
func (
	b *Box[K, V],
) MultiLineRecv() {}
func
NewLineFunc() {}
func /* inline */ InlineCommentFunc() {}
func (b *Box[K, V]) /* inline */ InlineCommentMethod() {}
`,
		"grouped_and_multiline.go": `package prop

const (
	Alpha = iota
	Beta
	Gamma, Delta = 10, 20
)

const
(
	NextLineParenConst = 42
)

var (
	v1 = func() int {
		return 1
	}()
	v2 = foo(
		1,
		2,
	)
	v3, v4 = 3, 4
	/* inline */ v5 int
)

var multiA,
	multiB = "a", "b"

type (
	T1 int
	T2[T any] = []T
	T3 struct {
		Field int
	}
	T4 interface {
		Do()
	}
)
`,
		"raw_strings_comments_semicolons.go": "package prop\n\n" +
			"const rawBefore = `/* not a real comment`\n" +
			"func AfterRawString() {}\n" +
			"const strWithBlock = \"/* not a real comment\"\n" +
			"func AfterQuotedBlockStart() {}\n" +
			"/*\nblock comment\n*/ func AfterBlockCommentSameLine() {}\n" +
			"var s1 = 1; var SemiVar = 2\n" +
			"func SemiA() {}; func SemiB() {}\n" +
			"type SemiTypeA int; type SemiTypeB string\n" +
			"const ( SemiConstA = 1; SemiConstB = 2 )\n" +
			"var _ = SemiB; func AfterExprSemi() {}\n",
		"large_const_group.go": largeConst.String(),
	}

	for name, src := range synthetic {
		t.Run("synthetic/"+name, func(t *testing.T) {
			syms, ok := extractGoSymbols(name, src)
			if !ok {
				t.Fatalf("extractGoSymbols(%q) failed to parse synthetic fixture", name)
			}
			if len(syms) == 0 {
				t.Fatalf("extractGoSymbols(%q) returned 0 symbols", name)
			}
			data := []byte(src)
			for _, sym := range syms {
				if !mayDeclareGoSymbol(data, []byte(sym.Name)) {
					t.Fatalf("FALSE NEGATIVE in %s: extractGoSymbols found %s %q (line %d), but mayDeclareGoSymbol returned false",
						name, sym.Kind, sym.Name, sym.Line)
				}
			}
		})
	}

	// Real-codebase property check: every symbol extracted by extractGoSymbols
	// across all .go files in this repository must return true from mayDeclareGoSymbol.
	var checkedFiles, checkedSyms int
	err := filepath.WalkDir(".", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "bin" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		syms, ok := extractGoSymbols(path, string(data))
		if !ok {
			return nil
		}
		checkedFiles++
		for _, sym := range syms {
			checkedSyms++
			if !mayDeclareGoSymbol(data, []byte(sym.Name)) {
				t.Errorf("FALSE NEGATIVE in %s: extractGoSymbols found %s %q (line %d), but mayDeclareGoSymbol returned false",
					path, sym.Kind, sym.Name, sym.Line)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo .go files: %v", err)
	}
	if checkedFiles == 0 || checkedSyms == 0 {
		t.Fatalf("expected to check repo .go files and symbols, checkedFiles=%d checkedSyms=%d", checkedFiles, checkedSyms)
	}
}

func TestMayDeclareGoSymbol_LinearBlockCommentAndRawString(t *testing.T) {
	// Guard against O(N^2) rescanning when many block comments or raw strings
	// contain fake declaration-shaped lines for the target symbol.
	var blockBuf strings.Builder
	blockBuf.WriteString("package pkg\n\n")
	for i := range 2000 {
		fmt.Fprintf(&blockBuf, "/* block %d\nfunc TargetFn() {}\n*/\n", i)
	}
	blockData := []byte(blockBuf.String())

	var rawBuf strings.Builder
	rawBuf.WriteString("package pkg\n\n")
	for i := range 2000 {
		fmt.Fprintf(&rawBuf, "var raw%d = `\nfunc TargetFn() {}\n`\n", i)
	}
	rawData := []byte(rawBuf.String())

	base := []byte("TargetFn")
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"2000_block_comments", blockData},
		{"2000_raw_strings", rawData},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if mayDeclareGoSymbol(tc.data, base) {
				t.Fatalf("mayDeclareGoSymbol returned true on %s decoy", tc.name)
			}
			allocs := testing.AllocsPerRun(5, func() {
				mayDeclareGoSymbolSink = mayDeclareGoSymbol(tc.data, base)
			})
			if allocs != 0 {
				t.Fatalf("mayDeclareGoSymbol allocated %.2f times/op on %s, want 0", allocs, tc.name)
			}
		})
	}
}

func TestMayDeclareGoSymbol_GrammarMatrixZeroFalseNegatives(t *testing.T) {
	// Combinatorial valid-Go matrix tested differentially against both go/parser
	// (extractGoSymbolsAST) and extractGoSymbols.
	prefixes := []string{
		"package p\n",
		"package p; ",
		"package p\n/* doc */ ",
		"package p\n/*\n// */ ",
		"package p\n/*\n end */ ",
		"package p\nfunc f() {}; ",
		"package p\nfunc f() {\n\treturn }; ",
		"package p\nimport \"io\"; ",
		"package p\ntype S struct{ x int }; ",
	}
	decls := []string{
		"func TargetSym() {}",
		"func\nTargetSym() {}",
		"func /* c */ TargetSym() {}",
		"func (r *S) TargetSym() {}",
		"func\n(r *S) TargetSym() {}",
		"func (\n\tr *S) TargetSym() {}",
		"func (\n\tr *S,\n) TargetSym() {}",
		"func (\n\tr *S,\n)\nTargetSym() {}",
		"func\n(r *S)\nTargetSym() {}",
		"const TargetSym = 1",
		"const\nTargetSym = 1",
		"const a, TargetSym = 1, 2",
		"const a,\n\tTargetSym = 1, 2",
		"const (TargetSym = 1)",
		"const\n(TargetSym = 1)",
		"const (\n\tTargetSym = 1\n)",
		"const /* a /* b */ (\n\tTargetSym = 1\n)",
		"const (\n\ta = 1; TargetSym = 2\n)",
		"var TargetSym = 1",
		"var\nTargetSym = 1",
		"var a,\n\tTargetSym = 1, 2",
		"var (\n\tTargetSym = 1\n)",
		"var (\n\t/* doc */ TargetSym = 1\n)",
		"var (\n\t/*\n\tcomment */ TargetSym = 1\n)",
		"type TargetSym int",
		"type\nTargetSym int",
		"type (TargetSym int)",
		"type\n(TargetSym int)",
		"type (\n\tTargetSym struct{}\n)",
	}

	checked := 0
	for _, pfx := range prefixes {
		for _, decl := range decls {
			src := pfx + decl + "\n"
			astSyms, ok := extractGoSymbolsAST("matrix.go", src)
			if !ok {
				continue
			}
			scanSyms, okScan := extractGoSymbols("matrix.go", src)
			if !okScan {
				t.Fatalf("extractGoSymbols failed on valid Go:\n%s", src)
			}
			checked++
			data := []byte(src)
			for _, sym := range astSyms {
				if !mayDeclareGoSymbol(data, []byte(sym.Name)) {
					t.Fatalf("FALSE NEGATIVE vs go/parser for %s %q:\n%s", sym.Kind, sym.Name, src)
				}
			}
			for _, sym := range scanSyms {
				if !mayDeclareGoSymbol(data, []byte(sym.Name)) {
					t.Fatalf("FALSE NEGATIVE vs extractGoSymbols for %s %q:\n%s", sym.Kind, sym.Name, src)
				}
			}
		}
	}
	if checked < 200 {
		t.Fatalf("expected at least 200 valid matrix combinations, checked %d", checked)
	}
}

func FuzzMayDeclareGoSymbol_ZeroFalseNegatives(f *testing.F) {
	seeds := []string{
		"package p\nfunc TargetFn() {}\n",
		"package p\ntype T struct{}\nfunc\n(r *T) TargetMethod() {}\n",
		"package p\n/* doc */ const (\n\tTargetConst = 1\n)\n",
		"package p\n/* doc */ func\nTargetFn() {}\n",
		"package p\nfunc Foo() {\n\treturn }; var TargetVar = 1\n",
		"package p; const (\n\tTargetConst = 1\n)\n",
		"package p\nfunc f() {}; var (\n\tTargetVar = 1\n)\n",
		"package p\n/*\n// */ func TargetFn() {}\n",
		"package p\n/*\n end */ func TargetFn() {}\n",
		"package p\nfunc (\n\tr *T) TargetMethod() {}\n",
		"package p\nfunc f() {\n\treturn }; var (\n\tTargetVar = 1\n)\n",
		"package p\nconst\n(TargetConst = 1)\n",
		"package p\nconst /* a /* b */ (\n\tTargetConst = 1\n)\n",
		"package p\nvar a,\n\tTargetVar = 1, 2\n",
		"package p\ntype (\n\tA struct{ x int }\n\tTargetType = A\n)\n",
		"package A\nfunc A(){0000}var B 0",
		"package A\nconst (a = 1)var B = 2\n",
		"package A\nvar(\nA!)",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		src := string(data)
		if astSyms, ok := extractGoSymbolsAST("fuzz.go", src); ok {
			for _, sym := range astSyms {
				if !mayDeclareGoSymbol(data, []byte(sym.Name)) {
					t.Fatalf("FALSE NEGATIVE vs go/parser for %s %q in:\n%q", sym.Kind, sym.Name, src)
				}
			}
		}
		if scanSyms, ok := extractGoSymbols("fuzz.go", src); ok {
			for _, sym := range scanSyms {
				if !mayDeclareGoSymbol(data, []byte(sym.Name)) {
					t.Fatalf("FALSE NEGATIVE vs extractGoSymbols for %s %q in:\n%q", sym.Kind, sym.Name, src)
				}
			}
		}
	})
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

func buildTSDecoyCallerFile(fileIdx int, symbol string, targetBytes int) []byte {
	var b strings.Builder
	b.Grow(targetBytes + 512)
	fmt.Fprintf(&b, "import { %s } from './target';\n\n", symbol)
	for fnIdx := 0; b.Len() < targetBytes; fnIdx++ {
		fmt.Fprintf(&b, "export function decoyCaller_%03d_%03d(n: number): number {\n", fileIdx, fnIdx)
		fmt.Fprintf(&b, "  // Call %s inside body\n", symbol)
		fmt.Fprintf(&b, "  const msg = \"calling %s\";\n", symbol)
		fmt.Fprintf(&b, "  let acc = msg.length + n;\n")
		fmt.Fprintf(&b, "  if (acc > 0) {\n    acc += %s(acc);\n  }\n", symbol)
		fmt.Fprintf(&b, "  return acc;\n}\n\n")
	}
	return []byte(b.String())
}

func buildPyDecoyCallerFile(fileIdx int, symbol string, targetBytes int) []byte {
	var b strings.Builder
	b.Grow(targetBytes + 512)
	fmt.Fprintf(&b, "from target import %s\n\n", symbol)
	for fnIdx := 0; b.Len() < targetBytes; fnIdx++ {
		fmt.Fprintf(&b, "def decoy_caller_%03d_%03d(n: int) -> int:\n", fileIdx, fnIdx)
		fmt.Fprintf(&b, "    # Call %s inside body\n", symbol)
		fmt.Fprintf(&b, "    msg = \"calling %s\"\n", symbol)
		fmt.Fprintf(&b, "    acc = len(msg) + n\n")
		fmt.Fprintf(&b, "    if acc > 0:\n        acc += %s(acc)\n", symbol)
		fmt.Fprintf(&b, "    return acc\n\n")
	}
	return []byte(b.String())
}

func buildSmaliDecoyCallerFile(fileIdx int, symbol string, targetBytes int) []byte {
	var b strings.Builder
	b.Grow(targetBytes + 512)
	fmt.Fprintf(&b, ".class public Lcallers/Decoy_%03d;\n.super Ljava/lang/Object;\n\n", fileIdx)
	for fnIdx := 0; b.Len() < targetBytes; fnIdx++ {
		fmt.Fprintf(&b, ".method public static decoyCaller_%03d_%03d(I)I # calls %s\n", fileIdx, fnIdx, symbol)
		fmt.Fprintf(&b, "    .locals 1\n")
		fmt.Fprintf(&b, "    invoke-static {p0}, Lcallers/Target;->%s(I)I\n", symbol)
		fmt.Fprintf(&b, "    move-result v0\n")
		fmt.Fprintf(&b, "    return v0\n")
		fmt.Fprintf(&b, ".end method\n\n")
	}
	return []byte(b.String())
}

func TestMayDeclareNonGoSymbol_UnitCases(t *testing.T) {
	tests := []struct {
		name string
		ext  string
		sym  string
		src  string
		want bool
	}{
		// Empty baseBytes always returns true conservatively.
		{"empty_baseBytes", ".ts", "", "const x = 1;\n", true},

		// TypeScript / JavaScript decoys vs declarations.
		{"ts_decoy_import_and_call", ".ts", "TargetSymbol", "import { TargetSymbol } from './x';\nexport function other() { return TargetSymbol(1); }\n", false},
		{"ts_export_function", ".ts", "TargetSymbol", "export function TargetSymbol(x: number) { return x; }\n", true},
		{"ts_export_async_function", ".ts", "TargetSymbol", "export async function TargetSymbol() { return 1; }\n", true},
		{"ts_export_const_value", ".ts", "TargetSymbol", "export const TargetSymbol = 42;\n", true},
		{"ts_arrow_const", ".ts", "TargetSymbol", "export const TargetSymbol = (x: number) => x + 1;\n", true},
		{"ts_class", ".ts", "TargetSymbol", "export abstract class TargetSymbol {}\n", true},
		{"ts_interface", ".ts", "TargetSymbol", "export interface TargetSymbol { id: string }\n", true},
		{"ts_class_method", ".ts", "TargetSymbol", "class Svc {\n  public async TargetSymbol(x: number) {\n    return x;\n  }\n}\n", true},
		{"ts_multiline_method", ".ts", "TargetSymbol", "class Svc {\n  public TargetSymbol(\n    a: number,\n  ): number {\n    return a;\n  }\n}\n", true},
		{"ts_crlf_decl", ".ts", "TargetSymbol", "import { x } from './a';\r\nexport function TargetSymbol() {\r\n  return 1;\r\n}\r\n", true},
		{"js_object_method", ".js", "TargetSymbol", "const obj = {\n  TargetSymbol: function() { return 1; }\n};\n", true},
		{"js_decoy_comment_only", ".js", "TargetSymbol", "// TargetSymbol is called below\nfoo(TargetSymbol);\n", false},

		// Python decoys vs declarations.
		{"py_decoy_import_and_call", ".py", "target_sym", "from mod import target_sym\n# def target_sym():\ndef caller():\n    return target_sym()\n", false},
		{"py_def", ".py", "target_sym", "def target_sym(x):\n    return x\n", true},
		{"py_async_def", ".py", "target_sym", "    async def target_sym(self, x):\n        return x\n", true},
		{"py_class", ".py", "TargetClass", "class TargetClass(Base):\n    pass\n", true},
		{"pyi_def_crlf", ".pyi", "target_sym", "def other() -> None: ...\r\ndef target_sym(x: int) -> int: ...\r\n", true},

		// Rust decoys vs declarations.
		{"rs_decoy_use_and_call", ".rs", "target_fn", "use crate::target_fn;\nfn caller() { target_fn(); }\n", false},
		{"rs_fn", ".rs", "target_fn", "fn target_fn(x: i32) -> i32 { x }\n", true},
		{"rs_pub_fn", ".rs", "target_fn", "pub async fn target_fn(x: i32) -> i32 { x }\n", true},
		{"rs_pub_crate_fn", ".rs", "target_fn", "pub(crate) fn target_fn() {}\n", true},
		{"rs_unsafe_fn", ".rs", "target_fn", "unsafe fn target_fn() {}\n", true},

		// Java / C++ decoys vs declarations.
		{"java_decoy", ".java", "targetMethod", "import pkg.Target;\nclass A { void run() { targetMethod(); } }\n", false},
		{"java_class", ".java", "TargetClass", "class TargetClass {\n}\n", true},
		{"java_interface", ".java", "TargetIface", "interface TargetIface {\n}\n", true},
		{"java_method", ".java", "targetMethod", "class A {\n    public targetMethod(int x) {\n        return x;\n    }\n}\n", true},
		{"cpp_decoy", ".cpp", "TargetClass", "#include \"TargetClass.hpp\"\nvoid run() { TargetClass c; }\n", false},
		{"cpp_class", ".cpp", "TargetClass", "class TargetClass {\npublic:\n    int v;\n};\n", true},
		{"cpp_method", ".cpp", "targetMethod", "class A {\n    targetMethod(int x) {\n        return x;\n    }\n};\n", true},

		// Smali decoys vs declarations (bare name and full signature).
		{"smali_decoy_invoke", ".smali", "targetMethod", ".method public static other()V # targetMethod\n    invoke-static {}, LA;->targetMethod(I)V\n.end method\n", false},
		{"smali_decoy_bare_method_comment", ".smali", "targetMethod", ".method   # targetMethod\n.end method\n", false},
		{"smali_bare_name", ".smali", "targetMethod", ".method public static targetMethod(I)V\n    return-void\n.end method\n", true},
		{"smali_full_sig", ".smali", "targetMethod(I)V", ".method public static targetMethod(I)V\n    return-void\n.end method\n", true},
		{"smali_tab_and_comment", ".smali", "targetMethod(I)V", ".method\tprivate targetMethod(I)V # inline comment\r\n    return-void\r\n.end method\r\n", true},
		{"smali_wrong_sig", ".smali", "targetMethod(J)V", ".method public static targetMethod(I)V\n    return-void\n.end method\n", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mayDeclareNonGoSymbol(tc.ext, []byte(tc.src), []byte(tc.sym))
			if got != tc.want {
				t.Fatalf("mayDeclareNonGoSymbol(%q, src, %q) = %v, want %v\nsrc:\n%s", tc.ext, tc.sym, got, tc.want, tc.src)
			}
			if tc.sym != "" {
				syms := extractSymbols("file"+tc.ext, tc.src)
				found := false
				for _, s := range syms {
					if matchesSymbolQuery(s, tc.sym) {
						found = true
						break
					}
				}
				if found && !got {
					t.Fatalf("FALSE NEGATIVE: extractSymbols found %q in %s, but mayDeclareNonGoSymbol returned false", tc.sym, tc.ext)
				}
			}
		})
	}
}

var mayDeclareNonGoSymbolSink bool

func TestMayDeclareNonGoSymbol_ZeroAllocs(t *testing.T) {
	cases := []struct {
		name string
		ext  string
		sym  string
		data []byte
	}{
		{"ts_decoy", ".ts", "TargetSymbol", buildTSDecoyCallerFile(0, "TargetSymbol", 48*1024)},
		{"py_decoy", ".py", "target_symbol", buildPyDecoyCallerFile(0, "target_symbol", 48*1024)},
		{"smali_decoy", ".smali", "targetMethod", buildSmaliDecoyCallerFile(0, "targetMethod", 48*1024)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := []byte(tc.sym)
			if mayDeclareNonGoSymbol(tc.ext, tc.data, base) {
				t.Fatalf("expected mayDeclareNonGoSymbol(%q) to return false on decoy file", tc.ext)
			}
			allocs := testing.AllocsPerRun(50, func() {
				mayDeclareNonGoSymbolSink = mayDeclareNonGoSymbol(tc.ext, tc.data, base)
			})
			if allocs != 0 {
				t.Fatalf("mayDeclareNonGoSymbol(%q) allocated %.2f times/op, want 0", tc.ext, allocs)
			}
		})
	}
}

func makeTSDecoyRepo(tb testing.TB, numDecoys int, decoySize int) string {
	tb.Helper()
	dir := tb.TempDir()
	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		tb.Fatalf("mkdir %s: %v", srcDir, err)
	}
	for i := range numDecoys {
		p := filepath.Join(srcDir, fmt.Sprintf("caller_%04d.ts", i))
		data := buildTSDecoyCallerFile(i, "TargetSymbol", decoySize)
		if err := os.WriteFile(p, data, 0644); err != nil {
			tb.Fatalf("write %s: %v", p, err)
		}
	}
	declSrc := "export function TargetSymbol(n: number): number {\n  return n + 1;\n}\n"
	if err := os.WriteFile(filepath.Join(srcDir, "zzz_decl.ts"), []byte(declSrc), 0644); err != nil {
		tb.Fatalf("write zzz_decl.ts: %v", err)
	}
	return dir
}

func makePyDecoyRepo(tb testing.TB, numDecoys int, decoySize int) string {
	tb.Helper()
	dir := tb.TempDir()
	srcDir := filepath.Join(dir, "pkg")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		tb.Fatalf("mkdir %s: %v", srcDir, err)
	}
	for i := range numDecoys {
		p := filepath.Join(srcDir, fmt.Sprintf("caller_%04d.py", i))
		data := buildPyDecoyCallerFile(i, "target_symbol", decoySize)
		if err := os.WriteFile(p, data, 0644); err != nil {
			tb.Fatalf("write %s: %v", p, err)
		}
	}
	declSrc := "def target_symbol(n: int) -> int:\n    return n + 1\n"
	if err := os.WriteFile(filepath.Join(srcDir, "zzz_decl.py"), []byte(declSrc), 0644); err != nil {
		tb.Fatalf("write zzz_decl.py: %v", err)
	}
	return dir
}

func TestFindSymbol_NonGoMultiLanguageAndEdgeCases(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		// Decoy with commented-out declaration inside block comment and template literal.
		"src/commented_decoy.ts": "/*\nexport function TargetSymbol() {}\n*/\nconst s = `\nexport function TargetSymbol() {}\n`;\nexport function realCaller() { return TargetSymbol(); }\n",
		// CRLF TypeScript file with multiline method signature.
		"src/crlf_multiline.ts": "export class Engine {\r\n  public TargetSymbol(\r\n    a: number,\r\n    b: number\r\n  ): number {\r\n    return a + b;\r\n  }\r\n}\r\n",
		// Python decoy + declaring file with CRLF.
		"py/decoy.py": "from mod import target_symbol\ndef caller():\n    return target_symbol(1)\n",
		"py/decl.py":  "async def target_symbol(x: int) -> int:\r\n    return x + 1\r\n",
		// Smali decoy + declaring file with overloaded signatures.
		"smali/decoy.smali": ".method public static caller()V\n    invoke-static {}, LA;->doWork(I)V\n    return-void\n.end method\n",
		"smali/decl.smali":  ".method public static doWork(I)V\n    return-void\n.end method\n\n.method public static doWork(Ljava/lang/String;)I\n    const/4 v0, 0x0\n    return v0\n.end method\n",
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	res := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: `({
			ts: fs.findSymbol("TargetSymbol", "**/*.ts", { includeText: true }),
			py: fs.findSymbol("target_symbol", "**/*.py"),
			smaliBare: fs.findSymbol("doWork", "**/*.smali"),
			smaliSig: fs.findSymbol("doWork(Ljava/lang/String;)I", "**/*.smali")
		})`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	raw, err := json.Marshal(res.Result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	type hit struct {
		File      string `json:"file"`
		Name      string `json:"name"`
		Kind      string `json:"kind"`
		Signature string `json:"signature"`
		Line      int    `json:"line"`
		EndLine   int    `json:"endLine"`
		Text      string `json:"text"`
	}
	var got struct {
		TS        []hit `json:"ts"`
		Py        []hit `json:"py"`
		SmaliBare []hit `json:"smaliBare"`
		SmaliSig  []hit `json:"smaliSig"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}

	// TS: block-comment/template decoy must be filtered out by extractSymbols; CRLF multiline method found.
	if len(got.TS) != 1 || got.TS[0].File != "src/crlf_multiline.ts" || got.TS[0].Kind != "method" || got.TS[0].Line != 2 || got.TS[0].EndLine != 7 || !strings.Contains(got.TS[0].Text, "return a + b;") {
		t.Fatalf("unexpected TS hits: %+v", got.TS)
	}
	// Python: decoy skipped, async def found.
	if len(got.Py) != 1 || got.Py[0].File != "py/decl.py" || got.Py[0].Kind != "def" || got.Py[0].Line != 1 || got.Py[0].EndLine != 2 {
		t.Fatalf("unexpected Python hits: %+v", got.Py)
	}
	// Smali bare: both overloads found.
	if len(got.SmaliBare) != 2 || got.SmaliBare[0].Signature != "(I)V" || got.SmaliBare[1].Signature != "(Ljava/lang/String;)I" {
		t.Fatalf("unexpected Smali bare hits: %+v", got.SmaliBare)
	}
	// Smali full signature: only matching overload found.
	if len(got.SmaliSig) != 1 || got.SmaliSig[0].File != "smali/decl.smali" || got.SmaliSig[0].Name != "doWork" || got.SmaliSig[0].Signature != "(Ljava/lang/String;)I" || got.SmaliSig[0].Line != 5 || got.SmaliSig[0].EndLine != 8 {
		t.Fatalf("unexpected Smali sig hits: %+v", got.SmaliSig)
	}
}

func TestFindSymbol_NonGoPrefilterSkipsDecoyParse(t *testing.T) {
	t.Run("TypeScript", func(t *testing.T) {
		dir := makeTSDecoyRepo(t, 60, 48*1024)
		res := runCodeExec(ExecRequest{
			Cwd:      dir,
			ReadOnly: true,
			Code:     `fs.findSymbol("TargetSymbol", "**/*.ts");`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		raw, _ := json.Marshal(res.Result)
		var hits []struct {
			File    string `json:"file"`
			Name    string `json:"name"`
			Kind    string `json:"kind"`
			Line    int    `json:"line"`
			EndLine int    `json:"endLine"`
		}
		if err := json.Unmarshal(raw, &hits); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(hits) != 1 || hits[0].File != "src/zzz_decl.ts" || hits[0].Kind != "function" || hits[0].Line != 1 || hits[0].EndLine != 3 {
			t.Fatalf("unexpected TS hits: %+v", hits)
		}

		// Without the non-Go prefilter, 60 x 48 KiB TS caller files allocate ~7 MiB/op
		// copying string(data) and splitting lines. With the prefilter, allocations stay well under 2 MiB/op.
		bm := testing.Benchmark(func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				r := runCodeExec(ExecRequest{
					Cwd:      dir,
					ReadOnly: true,
					Code:     `fs.findSymbol("TargetSymbol", "**/*.ts");`,
				})
				if r.Error != "" {
					b.Fatalf("findSymbol error: %s", r.Error)
				}
			}
		})
		const maxBytesPerOp = 2 << 20 // 2 MiB
		if bm.AllocedBytesPerOp() > maxBytesPerOp {
			t.Fatalf("fs.findSymbol allocated %d bytes/op across 60 decoy TS files (limit %d); prefilter may be bypassed", bm.AllocedBytesPerOp(), maxBytesPerOp)
		}
	})

	t.Run("Python", func(t *testing.T) {
		dir := makePyDecoyRepo(t, 60, 48*1024)
		res := runCodeExec(ExecRequest{
			Cwd:      dir,
			ReadOnly: true,
			Code:     `fs.findSymbol("target_symbol", "**/*.py");`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		raw, _ := json.Marshal(res.Result)
		var hits []struct {
			File    string `json:"file"`
			Name    string `json:"name"`
			Kind    string `json:"kind"`
			Line    int    `json:"line"`
			EndLine int    `json:"endLine"`
		}
		if err := json.Unmarshal(raw, &hits); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(hits) != 1 || hits[0].File != "pkg/zzz_decl.py" || hits[0].Kind != "def" || hits[0].Line != 1 || hits[0].EndLine != 2 {
			t.Fatalf("unexpected Python hits: %+v", hits)
		}

		bm := testing.Benchmark(func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				r := runCodeExec(ExecRequest{
					Cwd:      dir,
					ReadOnly: true,
					Code:     `fs.findSymbol("target_symbol", "**/*.py");`,
				})
				if r.Error != "" {
					b.Fatalf("findSymbol error: %s", r.Error)
				}
			}
		})
		const maxBytesPerOp = 2 << 20 // 2 MiB
		if bm.AllocedBytesPerOp() > maxBytesPerOp {
			t.Fatalf("fs.findSymbol allocated %d bytes/op across 60 decoy Python files (limit %d); prefilter may be bypassed", bm.AllocedBytesPerOp(), maxBytesPerOp)
		}
	})
}

func BenchmarkFindSymbol_TSDecoys(b *testing.B) {
	b.Run("200Decoys_48KiB", func(b *testing.B) {
		dir := makeTSDecoyRepo(b, 200, 48*1024)
		benchSearchCode(b, dir, `fs.findSymbol("TargetSymbol", "**/*.ts");`)
	})
	b.Run("200Decoys_NoMatchBaseline", func(b *testing.B) {
		dir := makeTSDecoyRepo(b, 200, 48*1024)
		benchSearchCode(b, dir, `fs.findSymbol("NoSuchSymbolXYZ", "**/*.ts");`)
	})
}

func BenchmarkFindSymbol_PyDecoys(b *testing.B) {
	b.Run("200Decoys_48KiB", func(b *testing.B) {
		dir := makePyDecoyRepo(b, 200, 48*1024)
		benchSearchCode(b, dir, `fs.findSymbol("target_symbol", "**/*.py");`)
	})
	b.Run("200Decoys_NoMatchBaseline", func(b *testing.B) {
		dir := makePyDecoyRepo(b, 200, 48*1024)
		benchSearchCode(b, dir, `fs.findSymbol("no_such_symbol_xyz", "**/*.py");`)
	})
}
