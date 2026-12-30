package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"code-mode-mcp/internal/safepath"
)

func createSymlinkOrSkip(t *testing.T, target, linkPath string) {
	t.Helper()
	if err := os.Symlink(target, linkPath); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable on Windows without privileges: %v", err)
		}
		t.Fatalf("os.Symlink(%q, %q) failed: %v", target, linkPath, err)
	}
}

func setupSymlinkContainmentFixture(t *testing.T) (wsDir, outsideDir string) {
	t.Helper()
	base := t.TempDir()
	wsDir = filepath.Join(base, "workspace")
	outsideDir = filepath.Join(base, "outside")
	subDir := filepath.Join(wsDir, "sub")

	for _, d := range []string{wsDir, outsideDir, subDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatalf("mkdir %q: %v", d, err)
		}
	}

	canaryContent := `package outside

// CANARY_SYMLINK_ESCAPE_MARKER_94821
func ExternalCanaryFunc() int {
	return SharedTargetHelper() + ExternalOnlyHelper()
}
`
	canaryPath := filepath.Join(outsideDir, "canary.go")
	if err := os.WriteFile(canaryPath, []byte(canaryContent), 0644); err != nil {
		t.Fatalf("write canary: %v", err)
	}

	workspaceContent := `package workspace

// WORKSPACE_REGULAR_MARKER_11111
func WorkspaceRegularFunc() int {
	return SharedTargetHelper()
}

func SharedTargetHelper() int {
	return 42
}
`
	workspaceFile := filepath.Join(wsDir, "workspace.go")
	if err := os.WriteFile(workspaceFile, []byte(workspaceContent), 0644); err != nil {
		t.Fatalf("write workspace.go: %v", err)
	}

	subContent := `package sub

// SUB_REGULAR_MARKER_22222
func SubRegularFunc() int {
	return 7
}
`
	if err := os.WriteFile(filepath.Join(subDir, "sub.go"), []byte(subContent), 0644); err != nil {
		t.Fatalf("write sub.go: %v", err)
	}

	// External symlink pointing to canary file outside workspace root
	createSymlinkOrSkip(t, canaryPath, filepath.Join(wsDir, "extlink.go"))
	// In-workspace symlink pointing to a regular file inside workspace root
	createSymlinkOrSkip(t, workspaceFile, filepath.Join(wsDir, "inlink.go"))
	// Dangling symlinks (pointing outside and inside workspace)
	createSymlinkOrSkip(t, filepath.Join(outsideDir, "nonexistent.go"), filepath.Join(wsDir, "dangling_ext.go"))
	createSymlinkOrSkip(t, filepath.Join(wsDir, "missing.go"), filepath.Join(wsDir, "dangling_int.go"))
	// Symlinked directories (inside workspace, self-loop, and outside workspace)
	createSymlinkOrSkip(t, subDir, filepath.Join(wsDir, "dirlink"))
	createSymlinkOrSkip(t, wsDir, filepath.Join(subDir, "loopdir"))
	createSymlinkOrSkip(t, outsideDir, filepath.Join(wsDir, "extdirlink"))

	return wsDir, outsideDir
}

func TestSandboxSymlinkContainment_SearchHelpers(t *testing.T) {
	wsDir, _ := setupSymlinkContainmentFixture(t)

	modes := []struct {
		name     string
		readOnly bool
	}{
		{name: "code_read", readOnly: true},
		{name: "code_exec", readOnly: false},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:      wsDir,
				ReadOnly: mode.readOnly,
				Code: `
					var allFiles = fs.glob("**/*");
					var extGlob = fs.glob("extlink.go");

					var grepExtAll = fs.grep("CANARY_SYMLINK_ESCAPE_MARKER_94821", "**/*");
					var grepExtDirect = fs.grep("CANARY_SYMLINK_ESCAPE_MARKER_94821", "extlink.go");
					var grepRegular = fs.grep("WORKSPACE_REGULAR_MARKER_11111", "**/*.go");

					var grepFnExtAll = fs.grepFn("CANARY_SYMLINK_ESCAPE_MARKER_94821", "**/*");
					var grepFnExtDirect = fs.grepFn("CANARY_SYMLINK_ESCAPE_MARKER_94821", "extlink.go");
					var grepFnRegular = fs.grepFn("WORKSPACE_REGULAR_MARKER_11111", "**/*.go");

					var findSymExt = fs.findSymbol("ExternalCanaryFunc", "**/*");
					var findSymRegular = fs.findSymbol("WorkspaceRegularFunc", "**/*.go");

					var callersExtOnly = fs.callers("ExternalOnlyHelper", "**/*");
					var callersShared = fs.callers("SharedTargetHelper", "**/*");

					({
						allFiles: allFiles,
						extGlob: extGlob,
						grepExtAll: grepExtAll,
						grepExtDirect: grepExtDirect,
						grepRegularFiles: grepRegular.map(function(h) { return h.file; }),
						grepFnExtAll: grepFnExtAll,
						grepFnExtDirect: grepFnExtDirect,
						grepFnRegularFiles: grepFnRegular.map(function(h) { return h.file; }),
						findSymExt: findSymExt,
						findSymRegularFiles: findSymRegular.map(function(h) { return h.file; }),
						callersExtOnly: callersExtOnly,
						callersSharedFiles: callersShared.map(function(h) { return h.file; })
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
				AllFiles            []string `json:"allFiles"`
				ExtGlob             []string `json:"extGlob"`
				GrepExtAll          []any    `json:"grepExtAll"`
				GrepExtDirect       []any    `json:"grepExtDirect"`
				GrepRegularFiles    []string `json:"grepRegularFiles"`
				GrepFnExtAll        []any    `json:"grepFnExtAll"`
				GrepFnExtDirect     []any    `json:"grepFnExtDirect"`
				GrepFnRegularFiles  []string `json:"grepFnRegularFiles"`
				FindSymExt          []any    `json:"findSymExt"`
				FindSymRegularFiles []string `json:"findSymRegularFiles"`
				CallersExtOnly      []any    `json:"callersExtOnly"`
				CallersSharedFiles  []string `json:"callersSharedFiles"`
			}
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("unmarshal result: %v", err)
			}

			// Verify fs.glob returns only regular workspace files and valid in-workspace file symlinks
			slices.Sort(got.AllFiles)
			wantFiles := []string{"inlink.go", "sub/sub.go", "workspace.go"}
			if strings.Join(got.AllFiles, ",") != strings.Join(wantFiles, ",") {
				t.Fatalf("fs.glob('**/*') = %v, want %v", got.AllFiles, wantFiles)
			}
			if len(got.ExtGlob) != 0 {
				t.Fatalf("fs.glob('extlink.go') = %v, want empty", got.ExtGlob)
			}

			// Verify external canary is never matched by grep, grepFn, findSymbol, callers
			if len(got.GrepExtAll) != 0 {
				t.Fatalf("fs.grep('**/*') leaked external canary: %v", got.GrepExtAll)
			}
			if len(got.GrepExtDirect) != 0 {
				t.Fatalf("fs.grep('extlink.go') leaked external canary: %v", got.GrepExtDirect)
			}
			if len(got.GrepFnExtAll) != 0 {
				t.Fatalf("fs.grepFn('**/*') leaked external canary: %v", got.GrepFnExtAll)
			}
			if len(got.GrepFnExtDirect) != 0 {
				t.Fatalf("fs.grepFn('extlink.go') leaked external canary: %v", got.GrepFnExtDirect)
			}
			if len(got.FindSymExt) != 0 {
				t.Fatalf("fs.findSymbol leaked external canary: %v", got.FindSymExt)
			}
			if len(got.CallersExtOnly) != 0 {
				t.Fatalf("fs.callers leaked external canary: %v", got.CallersExtOnly)
			}

			// Verify regular workspace files and valid in-workspace symlinks continue to match
			checkContainsRegularAndNoExt := func(name string, files []string) {
				t.Helper()
				hasWorkspace := false
				hasInlink := false
				for _, f := range files {
					if f == "extlink.go" {
						t.Fatalf("%s leaked extlink.go: %v", name, files)
					}
					if f == "workspace.go" {
						hasWorkspace = true
					}
					if f == "inlink.go" {
						hasInlink = true
					}
				}
				if !hasWorkspace {
					t.Fatalf("%s did not match regular workspace.go: %v", name, files)
				}
				if !hasInlink {
					t.Fatalf("%s did not match valid in-workspace symlink inlink.go: %v", name, files)
				}
			}
			checkContainsRegularAndNoExt("fs.grep", got.GrepRegularFiles)
			checkContainsRegularAndNoExt("fs.grepFn", got.GrepFnRegularFiles)
			checkContainsRegularAndNoExt("fs.findSymbol", got.FindSymRegularFiles)
			checkContainsRegularAndNoExt("fs.callers", got.CallersSharedFiles)
		})
	}
}

func TestScanFilesParallel_EnforcesContainmentDirectly(t *testing.T) {
	wsDir, _ := setupSymlinkContainmentFixture(t)
	sb := &sandbox{ctx: context.Background(), root: wsDir}

	candidates := []string{
		"extlink.go",
		"../outside/canary.go",
		"dangling_ext.go",
		"dangling_int.go",
		"dirlink",
		"extdirlink",
		"workspace.go",
		"inlink.go",
	}

	var mu sync.Mutex
	var scanned []string
	sb.scanFilesParallel(candidates, 0, func(idx int, rel string, data []byte) int {
		if strings.Contains(string(data), "CANARY_SYMLINK_ESCAPE_MARKER_94821") {
			t.Errorf("scanFilesParallel read external canary via %q", rel)
		}
		mu.Lock()
		scanned = append(scanned, rel)
		mu.Unlock()
		return 1
	})

	slices.Sort(scanned)
	want := []string{"inlink.go", "workspace.go"}
	if strings.Join(scanned, ",") != strings.Join(want, ",") {
		t.Fatalf("scanFilesParallel scanned %v, want %v", scanned, want)
	}
}

func TestWalkEntries_LiteralAndScopedPrefixAndSkipDirs(t *testing.T) {
	wsDir, _ := setupSymlinkContainmentFixture(t)

	// Add pkg/auth, node_modules, vendor, and generated subtrees.
	extraFiles := []string{
		"pkg/auth/handler.go",
		"pkg/auth/token.go",
		"pkg/auth/sub/jwt.go",
		"pkg/other/service.go",
		"node_modules/dep/index.js",
		"vendor/lib/a.go",
		"web/generated/gen.go",
		"pkg/api.gen.go",
	}
	for _, rel := range extraFiles {
		full := filepath.Join(wsDir, filepath.FromSlash(rel))
		mustMkdirAll(t, filepath.Dir(full))
		mustWriteFile(t, full, "package x\n")
	}

	realRoot, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	sb := &sandbox{ctx: context.Background(), root: wsDir, realRoot: realRoot}

	// 1. Literal-path lookup: regular file, in-workspace symlink, external symlink, dangling symlink, dir, symlinked-dir ancestor, defaultSkipDirs ancestor, ignored literal.
	t.Run("literal_regular_file", func(t *testing.T) {
		entries, trunc, err := sb.walkEntries("pkg/auth/handler.go", 100, nil)
		if err != nil || trunc {
			t.Fatalf("unexpected err=%v trunc=%v", err, trunc)
		}
		if len(entries) != 1 || entries[0].rel != "pkg/auth/handler.go" || !entries[0].verified {
			t.Fatalf("got %+v, want single verified pkg/auth/handler.go", entries)
		}
		wantAbs := filepath.Join(realRoot, "pkg", "auth", "handler.go")
		if entries[0].abs != wantAbs {
			t.Fatalf("abs = %q, want %q", entries[0].abs, wantAbs)
		}
	})

	t.Run("literal_in_workspace_symlink", func(t *testing.T) {
		entries, _, err := sb.walkEntries("inlink.go", 100, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].rel != "inlink.go" || !entries[0].verified {
			t.Fatalf("got %+v, want single verified inlink.go", entries)
		}
		wantAbs := filepath.Join(realRoot, "workspace.go")
		if entries[0].abs != wantAbs {
			t.Fatalf("inlink.go resolved abs = %q, want %q", entries[0].abs, wantAbs)
		}
	})

	for _, tc := range []struct {
		name    string
		pattern string
		ignore  []string
	}{
		{"literal_external_symlink", "extlink.go", nil},
		{"literal_dangling_ext", "dangling_ext.go", nil},
		{"literal_dangling_int", "dangling_int.go", nil},
		{"literal_directory", "pkg/auth", nil},
		{"literal_symlinked_dir_ancestor", "dirlink/sub.go", nil},
		{"literal_ext_symlinked_dir_ancestor", "extdirlink/canary.go", nil},
		{"literal_default_skip_dir_ancestor", "node_modules/dep/index.js", nil},
		{"literal_ignored", "vendor/lib/a.go", []string{"vendor/**"}},
		{"literal_missing", "pkg/auth/missing.go", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files, _, err := sb.walkFiles(tc.pattern, 100, tc.ignore)
			if err != nil {
				t.Fatal(err)
			}
			if len(files) != 0 {
				t.Fatalf("walkFiles(%q, ignore=%v) = %v, want empty", tc.pattern, tc.ignore, files)
			}
		})
	}

	// 2. Static-prefix traversal
	t.Run("static_prefix_traversal", func(t *testing.T) {
		files, _, err := sb.walkFiles("pkg/auth/**/*.go", 100, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"pkg/auth/handler.go", "pkg/auth/sub/jwt.go", "pkg/auth/token.go"}
		if strings.Join(files, ",") != strings.Join(want, ",") {
			t.Fatalf("got %v, want %v", files, want)
		}
	})

	// 3. Symlinked-prefix rejection & defaultSkipDirs prefix rejection & ignored prefix rejection
	for _, tc := range []struct {
		name    string
		pattern string
		ignore  []string
	}{
		{"symlinked_prefix_internal", "dirlink/**/*.go", nil},
		{"symlinked_prefix_external", "extdirlink/**/*.go", nil},
		{"default_skip_dir_prefix", "node_modules/**/*.js", nil},
		{"ignored_dir_prefix", "vendor/lib/**/*.go", []string{"vendor/**"}},
		{"missing_prefix", "doesnotexist/**/*.go", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files, _, err := sb.walkFiles(tc.pattern, 100, tc.ignore)
			if err != nil {
				t.Fatal(err)
			}
			if len(files) != 0 {
				t.Fatalf("walkFiles(%q, ignore=%v) = %v, want empty", tc.pattern, tc.ignore, files)
			}
		})
	}

	// 4. Directory-level ignore pruning preserves file-level ignore behavior
	t.Run("dir_ignore_pruning", func(t *testing.T) {
		files, _, err := sb.walkFiles("**/*.go", 100, []string{"vendor/**", "**/generated/**", "**/*.gen.go"})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if strings.HasPrefix(f, "vendor/") || strings.Contains(f, "/generated/") || strings.HasSuffix(f, ".gen.go") {
				t.Fatalf("ignored file leaked into result: %q (all=%v)", f, files)
			}
		}
		wantPresent := map[string]bool{
			"pkg/auth/handler.go":  false,
			"pkg/other/service.go": false,
			"workspace.go":         false,
			"inlink.go":            false,
		}
		for _, f := range files {
			if _, ok := wantPresent[f]; ok {
				wantPresent[f] = true
			}
		}
		for k, seen := range wantPresent {
			if !seen {
				t.Fatalf("expected %q in result, got %v", k, files)
			}
		}
	})
}

func TestScanEntriesParallel_ContainmentParity(t *testing.T) {
	wsDir, outsideDir := setupSymlinkContainmentFixture(t)
	realRoot, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	sb := &sandbox{ctx: context.Background(), root: wsDir, realRoot: realRoot}

	// Walk-verified entries should scan only regular workspace files and valid in-workspace file symlinks.
	walked, _, err := sb.walkEntries("**/*.go", 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var scannedWalked []string
	if _, err := sb.scanEntriesParallel(walked, 0, func(idx int, rel string, data []byte) int {
		if strings.Contains(string(data), "CANARY_SYMLINK_ESCAPE_MARKER_94821") {
			t.Errorf("scanEntriesParallel leaked external canary via %q", rel)
		}
		mu.Lock()
		scannedWalked = append(scannedWalked, rel)
		mu.Unlock()
		return 1
	}); err != nil {
		t.Fatalf("scanEntriesParallel(walked) returned unexpected error: %v", err)
	}
	slices.Sort(scannedWalked)
	wantWalked := []string{"inlink.go", "sub/sub.go", "workspace.go"}
	if strings.Join(scannedWalked, ",") != strings.Join(wantWalked, ",") {
		t.Fatalf("scanEntriesParallel(walked) = %v, want %v", scannedWalked, wantWalked)
	}

	// Unverified entries (verified: false) must enforce resolvePath containment, and
	// even verified entries pointing to a symlink or directory must be rejected by os.Lstat.
	mixed := []walkedFile{
		{rel: "extlink.go", verified: false},
		{rel: "../outside/canary.go", verified: false},
		{rel: "dangling_ext.go", verified: false},
		{rel: "extlink.go", abs: filepath.Join(realRoot, "extlink.go"), verified: true}, // symlink rejected by Lstat
		{rel: "dirlink", abs: filepath.Join(realRoot, "dirlink"), verified: true},       // symlink rejected by Lstat
		{rel: "sub", abs: filepath.Join(realRoot, "sub"), verified: true},               // dir rejected by Lstat
		{rel: "workspace.go", abs: filepath.Join(realRoot, "workspace.go"), verified: true},
		{rel: "inlink.go", abs: filepath.Join(realRoot, "workspace.go"), verified: true},
		{rel: "outside_unverified", abs: filepath.Join(outsideDir, "canary.go"), verified: false},
	}
	var scannedMixed []string
	if _, err := sb.scanEntriesParallel(mixed, 0, func(idx int, rel string, data []byte) int {
		if strings.Contains(string(data), "CANARY_SYMLINK_ESCAPE_MARKER_94821") {
			t.Errorf("scanEntriesParallel(mixed) leaked external canary via %q", rel)
		}
		mu.Lock()
		scannedMixed = append(scannedMixed, rel)
		mu.Unlock()
		return 1
	}); err != nil {
		t.Fatalf("scanEntriesParallel(mixed) returned unexpected error: %v", err)
	}
	slices.Sort(scannedMixed)
	wantMixed := []string{"inlink.go", "workspace.go"}
	if strings.Join(scannedMixed, ",") != strings.Join(wantMixed, ",") {
		t.Fatalf("scanEntriesParallel(mixed) = %v, want %v", scannedMixed, wantMixed)
	}
}

func build2000FileScopedTree(tb testing.TB) string {
	tb.Helper()
	root := tb.TempDir()
	// 1,500 files under vendor/ (15 dirs x 100 files)
	for d := range 15 {
		dir := filepath.Join(root, "vendor", fmt.Sprintf("dep%02d", d))
		mustMkdirAll(tb, dir)
		for i := range 100 {
			p := filepath.Join(dir, fmt.Sprintf("v_%03d.go", i))
			mustWriteFile(tb, p, "package dep\n")
		}
	}
	// 480 files under pkg/other/ (12 dirs x 40 files)
	for d := range 12 {
		dir := filepath.Join(root, "pkg", "other", fmt.Sprintf("mod%02d", d))
		mustMkdirAll(tb, dir)
		for i := range 40 {
			p := filepath.Join(dir, fmt.Sprintf("m_%03d.go", i))
			mustWriteFile(tb, p, "package other\n")
		}
	}
	// 20 files under pkg/auth/ (including pkg/auth/handler.go)
	authDir := filepath.Join(root, "pkg", "auth")
	mustMkdirAll(tb, authDir)
	mustWriteFile(tb, filepath.Join(authDir, "handler.go"), "package auth\nfunc AuthToken() {}\n")
	for i := 1; i < 20; i++ {
		p := filepath.Join(authDir, fmt.Sprintf("auth_%02d.go", i))
		mustWriteFile(tb, p, "package auth\n")
	}
	return root
}

func build500DeepFiles(tb testing.TB) string {
	tb.Helper()
	root := tb.TempDir()
	content := []byte("package deep\n\nfunc Work() int { return 42 }\n")
	for d := range 10 {
		dir := filepath.Join(root, "a", "b", "c", "d", fmt.Sprintf("e%02d", d))
		mustMkdirAll(tb, dir)
		for i := range 50 {
			p := filepath.Join(dir, fmt.Sprintf("f_%03d.go", i))
			mustWriteBytes(tb, p, content)
		}
	}
	return root
}

func TestWalkFiles_2000Files_ScopedAndPrunedAllocations(t *testing.T) {
	root := build2000FileScopedTree(t)
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	sb := &sandbox{ctx: context.Background(), root: root, realRoot: realRoot}

	fullAllocs := testing.AllocsPerRun(2, func() {
		files, _, err := sb.walkFiles("**/*.go", 5000, nil)
		if err != nil || len(files) != 2000 {
			t.Fatalf("full walk: len=%d err=%v", len(files), err)
		}
	})
	litAllocs := testing.AllocsPerRun(5, func() {
		files, _, err := sb.walkFiles("pkg/auth/handler.go", 5000, nil)
		if err != nil || len(files) != 1 {
			t.Fatalf("literal walk: len=%d err=%v", len(files), err)
		}
	})
	prefixAllocs := testing.AllocsPerRun(5, func() {
		files, _, err := sb.walkFiles("pkg/auth/**/*.go", 5000, nil)
		if err != nil || len(files) != 20 {
			t.Fatalf("prefix walk: len=%d err=%v", len(files), err)
		}
	})
	prunedAllocs := testing.AllocsPerRun(2, func() {
		files, _, err := sb.walkFiles("**/*.go", 5000, []string{"vendor/**"})
		if err != nil || len(files) != 500 {
			t.Fatalf("pruned walk: len=%d err=%v", len(files), err)
		}
	})

	if litAllocs*50 > fullAllocs {
		t.Fatalf("literal walk allocated %.0f vs full walk %.0f (expected >=50x fewer allocs)", litAllocs, fullAllocs)
	}
	if prefixAllocs*20 > fullAllocs {
		t.Fatalf("static-prefix walk allocated %.0f vs full walk %.0f (expected >=20x fewer allocs)", prefixAllocs, fullAllocs)
	}
	if prunedAllocs*2 > fullAllocs {
		t.Fatalf("pruned vendor/** walk allocated %.0f vs full walk %.0f (expected >=2x fewer allocs)", prunedAllocs, fullAllocs)
	}
}

func BenchmarkWalkFilesWaterfall(b *testing.B) {
	root2000 := build2000FileScopedTree(b)
	realRoot2000, err := filepath.EvalSymlinks(root2000)
	if err != nil {
		b.Fatal(err)
	}
	sb2000 := &sandbox{ctx: context.Background(), root: root2000, realRoot: realRoot2000}

	b.Run("FullRoot_2000Files", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			files, _, err := sb2000.walkFiles("**/*.go", 5000, nil)
			if err != nil || len(files) != 2000 {
				b.Fatalf("len=%d err=%v", len(files), err)
			}
		}
	})

	b.Run("LiteralPath_2000Files", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			files, _, err := sb2000.walkFiles("pkg/auth/handler.go", 5000, nil)
			if err != nil || len(files) != 1 {
				b.Fatalf("len=%d err=%v", len(files), err)
			}
		}
	})

	b.Run("StaticPrefix_2000Files", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			files, _, err := sb2000.walkFiles("pkg/auth/**/*.go", 5000, nil)
			if err != nil || len(files) != 20 {
				b.Fatalf("len=%d err=%v", len(files), err)
			}
		}
	})

	b.Run("IgnoredVendor_2000Files", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			files, _, err := sb2000.walkFiles("**/*.go", 5000, []string{"vendor/**"})
			if err != nil || len(files) != 500 {
				b.Fatalf("len=%d err=%v", len(files), err)
			}
		}
	})

	root500 := build500DeepFiles(b)
	realRoot500, err := filepath.EvalSymlinks(root500)
	if err != nil {
		b.Fatal(err)
	}
	sb500 := &sandbox{ctx: context.Background(), root: root500, realRoot: realRoot500}
	entries500, _, err := sb500.walkEntries("**/*.go", 5000, nil)
	if err != nil || len(entries500) != 500 {
		b.Fatalf("walkEntries 500 deep: len=%d err=%v", len(entries500), err)
	}
	files500 := make([]string, len(entries500))
	for i, e := range entries500 {
		files500[i] = e.rel
	}

	b.Run("ScanFilesParallel_500Deep", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			sb500.scanFilesParallel(files500, 0, func(idx int, rel string, data []byte) int {
				return len(data)
			})
		}
	})

	b.Run("ScanEntriesParallel_500Deep", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := sb500.scanEntriesParallel(entries500, 0, func(idx int, rel string, data []byte) int {
				return len(data)
			}); err != nil {
				b.Fatalf("scanEntriesParallel: %v", err)
			}
		}
	})
}

func TestVerifyWalkedRegularFile(t *testing.T) {
	wsDir, _ := setupSymlinkContainmentFixture(t)
	realRoot, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	sb := &sandbox{ctx: context.Background(), root: wsDir, realRoot: realRoot}

	t.Run("regular_file", func(t *testing.T) {
		p := filepath.Join(realRoot, "workspace.go")
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := sb.verifyWalkedRegularFile("workspace.go", p, fi.Mode())
		if !ok || got != p {
			t.Fatalf("verifyWalkedRegularFile(workspace.go) = (%q, %v), want (%q, true)", got, ok, p)
		}
	})

	t.Run("in_workspace_symlink", func(t *testing.T) {
		p := filepath.Join(realRoot, "inlink.go")
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(realRoot, "workspace.go")
		got, ok := sb.verifyWalkedRegularFile("inlink.go", p, fi.Mode())
		if !ok || got != want {
			t.Fatalf("verifyWalkedRegularFile(inlink.go) = (%q, %v), want (%q, true)", got, ok, want)
		}
	})

	for _, rel := range []string{
		"extlink.go",
		"dangling_ext.go",
		"dangling_int.go",
		"dirlink",
		"extdirlink",
		"sub",
	} {
		t.Run("reject_"+rel, func(t *testing.T) {
			p := filepath.Join(realRoot, rel)
			fi, err := os.Lstat(p)
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := sb.verifyWalkedRegularFile(rel, p, fi.Mode()); ok {
				t.Fatalf("verifyWalkedRegularFile(%q) = (%q, true), want rejected", rel, got)
			}
		})
	}

	t.Run("reject_non_regular_modes", func(t *testing.T) {
		p := filepath.Join(realRoot, "workspace.go")
		for _, mode := range []fs.FileMode{fs.ModeNamedPipe, fs.ModeSocket, fs.ModeDevice, fs.ModeDir} {
			if got, ok := sb.verifyWalkedRegularFile("workspace.go", p, mode); ok {
				t.Fatalf("verifyWalkedRegularFile(mode=%v) = (%q, true), want rejected", mode, got)
			}
		}
	})

	t.Run("reject_fifo_and_fifo_symlink", func(t *testing.T) {
		fifoWS, _, _ := setupFIFOWorkspace(t)
		fifoRoot, err := filepath.EvalSymlinks(fifoWS)
		if err != nil {
			t.Fatal(err)
		}
		fifoSB := &sandbox{ctx: context.Background(), root: fifoWS, realRoot: fifoRoot}

		for _, rel := range []string{"fifo.txt", "fifo_link.txt"} {
			p := filepath.Join(fifoRoot, rel)
			fi, err := os.Lstat(p)
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := fifoSB.verifyWalkedRegularFile(rel, p, fi.Mode()); ok {
				t.Fatalf("verifyWalkedRegularFile(%q) = (%q, true), want rejected", rel, got)
			}
		}
		regularP := filepath.Join(fifoRoot, "hello_link.txt")
		fi, err := os.Lstat(regularP)
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(fifoRoot, "hello.txt")
		if got, ok := fifoSB.verifyWalkedRegularFile("hello_link.txt", regularP, fi.Mode()); !ok || got != want {
			t.Fatalf("verifyWalkedRegularFile(hello_link.txt) = (%q, %v), want (%q, true)", got, ok, want)
		}
	})
}

func TestNarrowWalkRoot(t *testing.T) {
	wsDir, _ := setupSymlinkContainmentFixture(t)
	for _, rel := range []string{
		"pkg/auth/handler.go",
		"vendor/lib/a.go",
		"node_modules/dep/index.js",
	} {
		full := filepath.Join(wsDir, filepath.FromSlash(rel))
		mustMkdirAll(t, filepath.Dir(full))
		mustWriteFile(t, full, "x\n")
	}
	realRoot, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := safepath.OpenRoot(realRoot)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer pinned.Close()
	sb := &sandbox{
		ctx:        context.Background(),
		root:       realRoot,
		realRoot:   realRoot,
		pinnedRoot: pinned,
	}

	t.Run("empty_prefix_returns_real_root", func(t *testing.T) {
		got, ok := sb.narrowWalkRoot(realRoot, "", compiledGlobSet{})
		if !ok || got != realRoot {
			t.Fatalf("narrowWalkRoot(empty) = (%q, %v), want (%q, true)", got, ok, realRoot)
		}
	})

	t.Run("valid_nested_prefix", func(t *testing.T) {
		got, ok := sb.narrowWalkRoot(realRoot, "pkg/auth", compiledGlobSet{})
		want := filepath.Join(realRoot, "pkg", "auth")
		if !ok || got != want {
			t.Fatalf("narrowWalkRoot(pkg/auth) = (%q, %v), want (%q, true)", got, ok, want)
		}
	})

	for _, tc := range []struct {
		name   string
		prefix string
		ignore []string
	}{
		{"symlink_internal_dir", "dirlink", nil},
		{"symlink_external_dir", "extdirlink", nil},
		{"default_skip_dir", "node_modules/dep", nil},
		{"ignored_dir", "vendor/lib", []string{"vendor/**"}},
		{"missing_dir", "doesnotexist/sub", nil},
		{"regular_file_prefix", "workspace.go", nil},
	} {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			ignoreSet := compileGlobSet(tc.ignore)
			if got, ok := sb.narrowWalkRoot(realRoot, tc.prefix, ignoreSet); ok {
				t.Fatalf("narrowWalkRoot(%q, ignore=%v) = (%q, true), want rejected", tc.prefix, tc.ignore, got)
			}
		})
	}
}

func TestResolveWalkRealRoot(t *testing.T) {
	wsDir := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("resolves_when_realRoot_empty", func(t *testing.T) {
		sb := &sandbox{ctx: context.Background(), root: wsDir}
		got, ok, err := sb.resolveWalkRealRoot()
		if err != nil || !ok || got != filepath.Clean(realRoot) {
			t.Fatalf("resolveWalkRealRoot() = (%q, %v, %v), want (%q, true, nil)", got, ok, err, filepath.Clean(realRoot))
		}
	})

	t.Run("missing_root_returns_not_ok_without_error", func(t *testing.T) {
		sb := &sandbox{ctx: context.Background(), root: filepath.Join(wsDir, "nonexistent")}
		got, ok, err := sb.resolveWalkRealRoot()
		if err != nil || ok || got != "" {
			t.Fatalf("resolveWalkRealRoot(missing) = (%q, %v, %v), want (\"\", false, nil)", got, ok, err)
		}
	})
}

func buildMultiLevelGlobTree(tb testing.TB) string {
	tb.Helper()
	root := tb.TempDir()

	// 5 root .go files
	for i := range 5 {
		p := filepath.Join(root, fmt.Sprintf("root_%02d.go", i))
		mustWriteFile(tb, p, "package main\n")
	}

	// 5 src/*.ts files + 20 deep subdirs under src/ containing 40 .ts files each (800 deep files)
	srcDir := filepath.Join(root, "src")
	mustMkdirAll(tb, srcDir)
	for i := range 5 {
		p := filepath.Join(srcDir, fmt.Sprintf("top_%02d.ts", i))
		mustWriteFile(tb, p, "export const x = 1;\n")
	}
	for d := range 20 {
		deep := filepath.Join(srcDir, fmt.Sprintf("mod_%02d", d), "sub", "deep")
		mustMkdirAll(tb, deep)
		for i := range 40 {
			p := filepath.Join(deep, fmt.Sprintf("f_%02d.ts", i))
			mustWriteFile(tb, p, "export const y = 2;\n")
		}
	}

	// Brace-alternation targets under src/a/ and src/b/c/
	for _, rel := range []string{"src/a/one.ts", "src/b/c/two.ts", "src/b/c/d/three.ts"} {
		full := filepath.Join(root, filepath.FromSlash(rel))
		mustMkdirAll(tb, filepath.Dir(full))
		mustWriteFile(tb, full, "export const z = 3;\n")
	}

	// 10 pkg/<sub_i>/*.go dirs (2 direct .go files each = 20) + deep subdirs with 40 .go files each (1600 deep files)
	for d := range 10 {
		subDir := filepath.Join(root, "pkg", fmt.Sprintf("sub_%02d", d))
		mustMkdirAll(tb, subDir)
		for i := range 2 {
			p := filepath.Join(subDir, fmt.Sprintf("direct_%02d.go", i))
			mustWriteFile(tb, p, "package sub\n")
		}
		for k := range 4 {
			deep := filepath.Join(subDir, fmt.Sprintf("inner_%02d", k), "leaf")
			mustMkdirAll(tb, deep)
			for i := range 40 {
				p := filepath.Join(deep, fmt.Sprintf("deep_%02d.go", i))
				mustWriteFile(tb, p, "package leaf\n")
			}
		}
	}

	return root
}

func TestWalkFiles_MaxDepthPruning(t *testing.T) {
	root := buildMultiLevelGlobTree(t)
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	sb := &sandbox{ctx: context.Background(), root: root, realRoot: realRoot}

	// Verify exact match parity
	rootFiles, _, err := sb.walkFiles("*.go", 5000, nil)
	if err != nil || len(rootFiles) != 5 {
		t.Fatalf("*.go: got len=%d err=%v, want 5", len(rootFiles), err)
	}
	srcFiles, _, err := sb.walkFiles("src/*.ts", 5000, nil)
	if err != nil || len(srcFiles) != 5 {
		t.Fatalf("src/*.ts: got len=%d err=%v, want 5", len(srcFiles), err)
	}
	pkgFiles, _, err := sb.walkFiles("pkg/*/*.go", 5000, nil)
	if err != nil || len(pkgFiles) != 20 {
		t.Fatalf("pkg/*/*.go: got len=%d err=%v, want 20", len(pkgFiles), err)
	}
	braceFiles, _, err := sb.walkFiles("src/{a,b/c}/*.ts", 5000, nil)
	if err != nil || len(braceFiles) != 2 {
		t.Fatalf("src/{a,b/c}/*.ts: got len=%d (%v) err=%v, want 2", len(braceFiles), braceFiles, err)
	}
	allStarFiles, _, err := sb.walkFiles("*", 5000, nil)
	if err != nil || len(allStarFiles) != 5+5+800+3+20+1600 {
		t.Fatalf("*: got len=%d err=%v, want %d", len(allStarFiles), err, 5+5+800+3+20+1600)
	}

	// Verify allocation reduction compared to full recursive walk
	fullAllocs := testing.AllocsPerRun(2, func() {
		files, _, err := sb.walkFiles("**/*.go", 5000, nil)
		if err != nil || len(files) != 5+20+1600 {
			t.Fatalf("**/*.go: len=%d err=%v", len(files), err)
		}
	})
	rootAllocs := testing.AllocsPerRun(5, func() {
		files, _, err := sb.walkFiles("*.go", 5000, nil)
		if err != nil || len(files) != 5 {
			t.Fatalf("*.go: len=%d err=%v", len(files), err)
		}
	})
	srcAllocs := testing.AllocsPerRun(5, func() {
		files, _, err := sb.walkFiles("src/*.ts", 5000, nil)
		if err != nil || len(files) != 5 {
			t.Fatalf("src/*.ts: len=%d err=%v", len(files), err)
		}
	})
	pkgAllocs := testing.AllocsPerRun(5, func() {
		files, _, err := sb.walkFiles("pkg/*/*.go", 5000, nil)
		if err != nil || len(files) != 20 {
			t.Fatalf("pkg/*/*.go: len=%d err=%v", len(files), err)
		}
	})

	if rootAllocs*50 > fullAllocs {
		t.Fatalf("*.go allocated %.0f vs full walk %.0f (expected >=50x fewer allocs)", rootAllocs, fullAllocs)
	}
	if srcAllocs*20 > fullAllocs {
		t.Fatalf("src/*.ts allocated %.0f vs full walk %.0f (expected >=20x fewer allocs)", srcAllocs, fullAllocs)
	}
	if pkgAllocs*10 > fullAllocs {
		t.Fatalf("pkg/*/*.go allocated %.0f vs full walk %.0f (expected >=10x fewer allocs)", pkgAllocs, fullAllocs)
	}
}

func BenchmarkWalkFiles(b *testing.B) {
	root := buildMultiLevelGlobTree(b)
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		b.Fatal(err)
	}
	sb := &sandbox{ctx: context.Background(), root: root, realRoot: realRoot}

	b.Run("RootGlob", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			files, _, err := sb.walkFiles("*.go", 5000, nil)
			if err != nil || len(files) != 5 {
				b.Fatalf("len=%d err=%v", len(files), err)
			}
		}
	})

	b.Run("SrcPrefixGlob", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			files, _, err := sb.walkFiles("src/*.ts", 5000, nil)
			if err != nil || len(files) != 5 {
				b.Fatalf("len=%d err=%v", len(files), err)
			}
		}
	})

	b.Run("TwoLevelGlob", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			files, _, err := sb.walkFiles("pkg/*/*.go", 5000, nil)
			if err != nil || len(files) != 20 {
				b.Fatalf("len=%d err=%v", len(files), err)
			}
		}
	})

	b.Run("FullRecursiveGlob", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			files, _, err := sb.walkFiles("**/*.go", 5000, nil)
			if err != nil || len(files) != 1625 {
				b.Fatalf("len=%d err=%v", len(files), err)
			}
		}
	})
}

func TestWalkEntries_ParallelDeterminismTruncationAndCancel(t *testing.T) {
	root := build2000FileScopedTree(t)
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	sb := &sandbox{ctx: context.Background(), root: root, realRoot: realRoot}

	t.Run("exact_maxFiles_not_truncated", func(t *testing.T) {
		entries, truncated, err := sb.walkEntries("**/*.go", 2000, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if truncated {
			t.Fatalf("expected truncated=false when file count equals maxFiles (2000)")
		}
		if len(entries) != 2000 {
			t.Fatalf("expected 2000 entries, got %d", len(entries))
		}
		for i := 1; i < len(entries); i++ {
			if entries[i-1].rel >= entries[i].rel {
				t.Fatalf("entries not strictly sorted at %d: %q >= %q", i, entries[i-1].rel, entries[i].rel)
			}
		}
	})

	t.Run("early_stop_truncation_sorted_and_capped", func(t *testing.T) {
		const capLimit = 75
		entries, truncated, err := sb.walkEntries("**/*.go", capLimit, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !truncated {
			t.Fatalf("expected truncated=true when matching files exceed %d", capLimit)
		}
		if len(entries) != capLimit {
			t.Fatalf("expected %d entries, got %d", capLimit, len(entries))
		}
		for i := 1; i < len(entries); i++ {
			if entries[i-1].rel >= entries[i].rel {
				t.Fatalf("truncated entries not strictly sorted at %d: %q >= %q", i, entries[i-1].rel, entries[i].rel)
			}
		}
	})

	t.Run("determinism_and_sequential_parity", func(t *testing.T) {
		want, trunc, err := sb.walkFiles("**/*.go", 5000, []string{"vendor/**"})
		if err != nil || trunc {
			t.Fatalf("parallel walk: trunc=%v err=%v", trunc, err)
		}
		for range 5 {
			got, trunc2, err2 := sb.walkFiles("**/*.go", 5000, []string{"vendor/**"})
			if err2 != nil || trunc2 {
				t.Fatalf("repeat parallel walk: trunc=%v err=%v", trunc2, err2)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("parallel walk output is non-deterministic")
			}
		}

		// Force sequential fallback via GOMAXPROCS(1) and verify exact parity.
		prev := runtime.GOMAXPROCS(1)
		defer runtime.GOMAXPROCS(prev)
		seq, truncSeq, errSeq := sb.walkFiles("**/*.go", 5000, []string{"vendor/**"})
		if errSeq != nil || truncSeq {
			t.Fatalf("sequential fallback walk: trunc=%v err=%v", truncSeq, errSeq)
		}
		if !slices.Equal(seq, want) {
			t.Fatalf("sequential fallback output differs from parallel output")
		}
	})

	t.Run("context_cancellation_stops_parallel_walk", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cancelSB := &sandbox{ctx: ctx, root: root, realRoot: realRoot}
		var seen atomic.Int32
		_, _, err := cancelSB.walkEntriesFiltered("**/*.go", 5000, nil, func(rel string) bool {
			if seen.Add(1) == 25 {
				cancel()
			}
			return true
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})

	t.Run("flat_root_no_subdirs_sequential_path", func(t *testing.T) {
		flatDir := t.TempDir()
		for _, name := range []string{"c.go", "a.go", "b.go", "readme.md"} {
			mustWriteFile(t, filepath.Join(flatDir, name), "package flat\n")
		}
		realFlat, err := filepath.EvalSymlinks(flatDir)
		if err != nil {
			t.Fatal(err)
		}
		flatSB := &sandbox{ctx: context.Background(), root: flatDir, realRoot: realFlat}
		got, trunc, err := flatSB.walkFiles("*.go", 100, nil)
		if err != nil || trunc {
			t.Fatalf("flat walk: trunc=%v err=%v", trunc, err)
		}
		want := []string{"a.go", "b.go", "c.go"}
		if !slices.Equal(got, want) {
			t.Fatalf("flat walk = %v, want %v", got, want)
		}
	})

	t.Run("allow_receives_immutable_strings_under_parallel_walk", func(t *testing.T) {
		var mu sync.Mutex
		var seen []string
		entries, trunc, err := sb.walkEntriesFiltered("**/*.go", 5000, []string{"vendor/**"}, func(rel string) bool {
			mu.Lock()
			seen = append(seen, rel)
			mu.Unlock()
			return true
		})
		if err != nil || trunc {
			t.Fatalf("walkEntriesFiltered: trunc=%v err=%v", trunc, err)
		}
		slices.Sort(seen)
		want := make([]string, len(entries))
		for i, e := range entries {
			want[i] = e.rel
		}
		if !slices.Equal(seen, want) {
			t.Fatalf("retained allow strings mismatch: got %d entries, want %d", len(seen), len(want))
		}
	})

	t.Run("parallel_symlink_containment", func(t *testing.T) {
		wsDir, _ := setupSymlinkContainmentFixture(t)
		symRealRoot, err := filepath.EvalSymlinks(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		// Add extra subdirs so parallel workers run alongside the symlink fixtures.
		for i := range 8 {
			dir := filepath.Join(wsDir, fmt.Sprintf("par_%d", i))
			mustMkdirAll(t, dir)
			mustWriteFile(t, filepath.Join(dir, "ok.go"), "package p\n")
		}
		symSB := &sandbox{ctx: context.Background(), root: wsDir, realRoot: symRealRoot}
		got, trunc, err := symSB.walkFiles("**/*.go", 500, nil)
		if err != nil || trunc {
			t.Fatalf("parallel symlink walk: trunc=%v err=%v", trunc, err)
		}
		if !slices.Contains(got, "inlink.go") || !slices.Contains(got, "workspace.go") {
			t.Fatalf("expected in-workspace files in %v", got)
		}
		for _, forbidden := range []string{"extlink.go", "dangling_ext.go", "dangling_int.go"} {
			if slices.Contains(got, forbidden) {
				t.Fatalf("forbidden symlink %q leaked in %v", forbidden, got)
			}
		}
	})
}

func TestSearchDirGlobExpansionAndContainment(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	mustMkdirAll(t, filepath.Join(ws, "pkg", "sub"))
	mustMkdirAll(t, filepath.Join(ws, "app", "users", "[id]"))
	mustMkdirAll(t, filepath.Join(ws, "node_modules"))
	mustMkdirAll(t, outside)
	mustWriteFile(t, filepath.Join(ws, "node_modules", "skip.go"), "package nm\nfunc TargetSkip() {}\n")
	mustWriteFile(t, filepath.Join(ws, "pkg", "a.go"), "package pkg\nfunc TargetA() {}\n")
	mustWriteFile(t, filepath.Join(ws, "pkg", "sub", "b.go"), "package sub\nfunc TargetB() { TargetA() }\n")
	mustWriteFile(t, filepath.Join(ws, "app", "users", "[id]", "page.go"), "package page\nfunc BracketPage() {}\n")
	mustWriteFile(t, filepath.Join(outside, "leak.go"), "package outside\nfunc TargetLeak() {}\n")
	mustSymlink(t, outside, filepath.Join(ws, "extdir"))

	res := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code: `({
			dir: fs.grep("Target", "pkg").map(h => h.file),
			dirSlash: fs.grep("Target", "pkg/").map(h => h.file),
			dot: fs.grep("Target", ".").map(h => h.file),
			file: fs.grep("Target", "pkg/a.go").map(h => h.file),
			sym: fs.findSymbol("TargetA", "pkg").map(s => s.file + ":" + s.name),
			gfn: fs.grepFn("TargetB", "pkg").map(f => f.file + ":" + f.symbol),
			cal: fs.callers("TargetA", "pkg").map(c => c.file + ":" + c.caller),
			extDir: fs.grep("TargetLeak", "extdir").map(h => h.file),
			extDotDot: fs.grep("Target", "extdir/..").map(h => h.file),
			pkgDotDot: fs.grep("Target", "pkg/..").map(h => h.file),
			skipDir: fs.grep("TargetSkip", "node_modules").map(h => h.file),
			parent: fs.grep("TargetLeak", "../outside").map(h => h.file),
			bracket: fs.grep("BracketPage", "app/users/[id]").map(h => h.file),
		})`,
	})
	if res.Error != "" {
		t.Fatalf("code_read failed: %s", res.Error)
	}
	var got struct {
		Dir       []string `json:"dir"`
		DirSlash  []string `json:"dirSlash"`
		Dot       []string `json:"dot"`
		File      []string `json:"file"`
		Sym       []string `json:"sym"`
		GFn       []string `json:"gfn"`
		Cal       []string `json:"cal"`
		ExtDir    []string `json:"extDir"`
		ExtDotDot []string `json:"extDotDot"`
		PkgDotDot []string `json:"pkgDotDot"`
		SkipDir   []string `json:"skipDir"`
		Parent    []string `json:"parent"`
		Bracket   []string `json:"bracket"`
	}
	raw, err := json.Marshal(res.Result)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal failed: %v (%s)", err, string(raw))
	}
	wantPkg := []string{"pkg/a.go", "pkg/sub/b.go"}
	if !slices.Equal(got.Dir, wantPkg) || !slices.Equal(got.DirSlash, wantPkg) || !slices.Equal(got.Dot, wantPkg) {
		t.Fatalf("unexpected dir expansion results: dir=%v dirSlash=%v dot=%v", got.Dir, got.DirSlash, got.Dot)
	}
	if !slices.Equal(got.File, []string{"pkg/a.go"}) || !slices.Equal(got.Sym, []string{"pkg/a.go:TargetA"}) || !slices.Equal(got.GFn, []string{"pkg/sub/b.go:TargetB"}) || !slices.Equal(got.Cal, []string{"pkg/sub/b.go:TargetB"}) {
		t.Fatalf("unexpected file/sym/gfn/cal results: file=%v sym=%v gfn=%v cal=%v", got.File, got.Sym, got.GFn, got.Cal)
	}
	if !slices.Equal(got.Bracket, []string{"app/users/[id]/page.go"}) {
		t.Fatalf("unexpected bracket dir expansion result: %v", got.Bracket)
	}
	if len(got.ExtDir) != 0 || len(got.ExtDotDot) != 0 || len(got.PkgDotDot) != 0 || len(got.SkipDir) != 0 || len(got.Parent) != 0 {
		t.Fatalf("unexpected traversal leak: extDir=%v extDotDot=%v pkgDotDot=%v skipDir=%v parent=%v", got.ExtDir, got.ExtDotDot, got.PkgDotDot, got.SkipDir, got.Parent)
	}
}

func TestMergeWalkedFiles(t *testing.T) {
	t.Run("empty_inputs", func(t *testing.T) {
		if got := mergeWalkedSlices[walkedFile](nil, nil); got != nil {
			t.Fatalf("expected nil for nil inputs, got %v", got)
		}
		if got := mergeWalkedSlices([]walkedFile{}, [][]walkedFile{nil, {}}); got != nil {
			t.Fatalf("expected nil for empty slices, got %v", got)
		}
	})

	t.Run("single_non_empty_root_reused_without_copy", func(t *testing.T) {
		rootOut := []walkedFile{{rel: "a.go", abs: "/ws/a.go", verified: true}}
		got := mergeWalkedSlices(rootOut, [][]walkedFile{nil, {}})
		if !slices.Equal(got, rootOut) {
			t.Fatalf("got %v, want %v", got, rootOut)
		}
		if &got[0] != &rootOut[0] {
			t.Fatalf("expected single non-empty rootOut slice to be reused without copying")
		}
	})

	t.Run("single_non_empty_worker_reused_without_copy", func(t *testing.T) {
		workerOut := []walkedFile{
			{rel: "pkg/a.go", abs: "/ws/pkg/a.go", verified: true},
			{rel: "pkg/b.go", abs: "/ws/pkg/b.go", verified: true},
		}
		got := mergeWalkedSlices(nil, [][]walkedFile{nil, workerOut, {}})
		if !slices.Equal(got, workerOut) {
			t.Fatalf("got %v, want %v", got, workerOut)
		}
		if &got[0] != &workerOut[0] {
			t.Fatalf("expected single non-empty worker slice to be reused without copying")
		}
	})

	t.Run("multi_worker_merge_with_root", func(t *testing.T) {
		rootOut := []walkedFile{{rel: "root.go", abs: "/ws/root.go", verified: true}}
		w0 := []walkedFile{{rel: "a/1.go", abs: "/ws/a/1.go", verified: true}}
		w2 := []walkedFile{
			{rel: "b/1.go", abs: "/ws/b/1.go", verified: true},
			{rel: "b/2.go", abs: "/ws/b/2.go", verified: true},
		}
		got := mergeWalkedSlices(rootOut, [][]walkedFile{w0, nil, w2, {}})
		want := []walkedFile{rootOut[0], w0[0], w2[0], w2[1]}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("multi_worker_merge_without_root", func(t *testing.T) {
		w0 := []walkedFile{{rel: "a/1.go", abs: "/ws/a/1.go", verified: true}}
		w1 := []walkedFile{{rel: "b/1.go", abs: "/ws/b/1.go", verified: true}}
		got := mergeWalkedSlices(nil, [][]walkedFile{w0, w1})
		want := []walkedFile{w0[0], w1[0]}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})
}

func TestMergeWalkedSlices_Strings(t *testing.T) {
	if got := mergeWalkedSlices[string](nil, nil); got != nil {
		t.Fatalf("expected nil for nil inputs, got %v", got)
	}
	rootOut := []string{"a.go"}
	if got := mergeWalkedSlices(rootOut, [][]string{nil, {}}); !slices.Equal(got, rootOut) || &got[0] != &rootOut[0] {
		t.Fatalf("expected single non-empty root slice to be reused without copy, got %v", got)
	}
	w0 := []string{"a/1.go"}
	w1 := []string{"b/1.go", "b/2.go"}
	got := mergeWalkedSlices(rootOut, [][]string{w0, nil, w1})
	want := []string{"a.go", "a/1.go", "b/1.go", "b/2.go"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestWalkFiles_ParityWithWalkEntries(t *testing.T) {
	wsDir, _ := setupSymlinkContainmentFixture(t)
	extraFiles := []string{
		"pkg/auth/handler.go",
		"pkg/auth/token.go",
		"pkg/auth/sub/jwt.go",
		"pkg/other/service.go",
		"src/top.ts",
		"src/deep/sub/leaf.ts",
		"node_modules/dep/index.js",
		"vendor/lib/a.go",
		"web/generated/gen.go",
		"pkg/api.gen.go",
	}
	for _, rel := range extraFiles {
		full := filepath.Join(wsDir, filepath.FromSlash(rel))
		mustMkdirAll(t, filepath.Dir(full))
		mustWriteFile(t, full, "package x\n")
	}

	realRoot, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	sb := &sandbox{ctx: context.Background(), root: wsDir, realRoot: realRoot}

	relFromEntries := func(entries []walkedFile) []string {
		if len(entries) == 0 {
			return nil
		}
		out := make([]string, len(entries))
		for i, e := range entries {
			out[i] = e.rel
		}
		return out
	}

	cases := []struct {
		name    string
		pattern string
		ignore  []string
	}{
		{"regular_and_symlinks", "**/*.go", nil},
		{"ignored_paths_and_dir_pruning", "**/*.go", []string{"vendor/**", "**/generated/**", "**/*.gen.go"}},
		{"literal_regular", "pkg/auth/handler.go", nil},
		{"literal_in_workspace_symlink", "inlink.go", nil},
		{"literal_escaping_symlink", "extlink.go", nil},
		{"literal_ignored", "vendor/lib/a.go", []string{"vendor/**"}},
		{"literal_missing", "pkg/auth/missing.go", nil},
		{"static_prefix", "pkg/auth/**/*.go", nil},
		{"max_depth_root", "*.go", nil},
		{"max_depth_src", "src/*.ts", nil},
		{"max_depth_two_level", "pkg/*/*.go", nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files, truncFiles, errFiles := sb.walkFiles(tc.pattern, 500, tc.ignore)
			entries, truncEntries, errEntries := sb.walkEntries(tc.pattern, 500, tc.ignore)
			if errFiles != nil || errEntries != nil {
				t.Fatalf("unexpected errors: walkFiles=%v walkEntries=%v", errFiles, errEntries)
			}
			if truncFiles != truncEntries {
				t.Fatalf("truncated mismatch: walkFiles=%v walkEntries=%v", truncFiles, truncEntries)
			}
			want := relFromEntries(entries)
			if !slices.Equal(files, want) {
				t.Fatalf("walkFiles(%q, ignore=%v) = %v, want %v", tc.pattern, tc.ignore, files, want)
			}
			for _, f := range files {
				if f == "extlink.go" || f == "dangling_ext.go" || f == "dangling_int.go" {
					t.Fatalf("forbidden symlink %q leaked in walkFiles", f)
				}
			}
		})
	}

	t.Run("max_files_truncation", func(t *testing.T) {
		allEntries, allTrunc, err := sb.walkEntries("**/*.go", 500, nil)
		if err != nil || allTrunc {
			t.Fatalf("full walkEntries: trunc=%v err=%v", allTrunc, err)
		}
		allSet := make(map[string]bool, len(allEntries))
		for _, e := range allEntries {
			allSet[e.rel] = true
		}

		const capLimit = 3
		files, truncated, err := sb.walkFiles("**/*.go", capLimit, nil)
		if err != nil {
			t.Fatalf("walkFiles truncation error: %v", err)
		}
		if !truncated {
			t.Fatalf("expected truncated=true for maxFiles=%d", capLimit)
		}
		if len(files) != capLimit {
			t.Fatalf("expected %d files, got %d (%v)", capLimit, len(files), files)
		}
		for i, f := range files {
			if !allSet[f] {
				t.Fatalf("truncated result %q not in full valid workspace set", f)
			}
			if i > 0 && files[i-1] >= f {
				t.Fatalf("truncated results not strictly sorted at %d: %q >= %q", i, files[i-1], f)
			}
		}
	})
}

func TestWalkFiles_NoWorkspaceRootBackingRetention(t *testing.T) {
	buildTree := func(root string) {
		for d := range 5 {
			dir := filepath.Join(root, fmt.Sprintf("pkg%02d", d))
			mustMkdirAll(t, dir)
			for i := range 100 {
				mustWriteFile(t, filepath.Join(dir, fmt.Sprintf("file_%03d.go", i)), "package p\n")
			}
		}
	}

	shortBase := t.TempDir()
	shortRoot := filepath.Join(shortBase, "w")
	buildTree(shortRoot)
	shortReal, err := filepath.EvalSymlinks(shortRoot)
	if err != nil {
		t.Fatal(err)
	}

	longBase := t.TempDir()
	longRoot := filepath.Join(longBase, strings.Repeat("long_workspace_root_prefix/", 10)+"w")
	buildTree(longRoot)
	longReal, err := filepath.EvalSymlinks(longRoot)
	if err != nil {
		t.Fatal(err)
	}

	prefixDelta := len(longReal) - len(shortReal)
	if prefixDelta < 200 {
		t.Fatalf("expected at least 200-byte root prefix difference, got %d", prefixDelta)
	}

	shortSB := &sandbox{ctx: context.Background(), root: shortRoot, realRoot: shortReal}
	longSB := &sandbox{ctx: context.Background(), root: longRoot, realRoot: longReal}

	shortFiles, _, err := shortSB.walkFiles("**/*.go", 1000, nil)
	if err != nil || len(shortFiles) != 500 {
		t.Fatalf("short walkFiles: len=%d err=%v", len(shortFiles), err)
	}
	longFiles, _, err := longSB.walkFiles("**/*.go", 1000, nil)
	if err != nil || len(longFiles) != 500 {
		t.Fatalf("long walkFiles: len=%d err=%v", len(longFiles), err)
	}
	if !slices.Equal(shortFiles, longFiles) {
		t.Fatalf("short and long root walkFiles returned different relative paths")
	}

	// Verify no returned relative path aliases the workspace root string backing array.
	rootStart := uintptr(unsafe.Pointer(unsafe.StringData(longReal)))
	rootEnd := rootStart + uintptr(len(longReal))
	for _, rel := range longFiles {
		ptr := uintptr(unsafe.Pointer(unsafe.StringData(rel)))
		if ptr >= rootStart && ptr < rootEnd {
			t.Fatalf("relative path %q shares backing storage with workspace root", rel)
		}
	}

	// If walkFiles allocated full absolute paths per regular file (as joinAbsChild +
	// childRelFromAbs would), a ~270-byte deeper root across 500 files would add
	// ~135 KB/op. With independent relBuf copies, only the 5 subdirectory tasks grow (~1.5 KB).
	shortRes := testing.Benchmark(func(b *testing.B) {
		for range b.N {
			files, _, err := shortSB.walkFiles("**/*.go", 1000, nil)
			if err != nil || len(files) != 500 {
				b.Fatalf("len=%d err=%v", len(files), err)
			}
		}
	})
	longRes := testing.Benchmark(func(b *testing.B) {
		for range b.N {
			files, _, err := longSB.walkFiles("**/*.go", 1000, nil)
			if err != nil || len(files) != 500 {
				b.Fatalf("len=%d err=%v", len(files), err)
			}
		}
	})
	entriesRes := testing.Benchmark(func(b *testing.B) {
		for range b.N {
			entries, _, err := longSB.walkEntries("**/*.go", 1000, nil)
			if err != nil || len(entries) != 500 {
				b.Fatalf("len=%d err=%v", len(entries), err)
			}
		}
	})

	bytesDelta := longRes.AllocedBytesPerOp() - shortRes.AllocedBytesPerOp()
	expectedIfRootPinned := int64(500 * prefixDelta)
	if bytesDelta > expectedIfRootPinned/4 {
		t.Fatalf("walkFiles bytes/op grew by %d bytes for +%d-byte root across 500 files (short=%d, long=%d); relative paths appear to retain workspace root prefix",
			bytesDelta, prefixDelta, shortRes.AllocedBytesPerOp(), longRes.AllocedBytesPerOp())
	}
	if longRes.AllocedBytesPerOp() >= entriesRes.AllocedBytesPerOp() {
		t.Fatalf("expected walkFiles (%d B/op) to allocate fewer bytes than walkEntries (%d B/op)",
			longRes.AllocedBytesPerOp(), entriesRes.AllocedBytesPerOp())
	}
}

func TestWalkEntriesFiltered_EarlyAllowAndAllowView(t *testing.T) {
	root := t.TempDir()
	for d := range 6 {
		dir := filepath.Join(root, fmt.Sprintf("dir_%02d", d))
		mustMkdirAll(t, dir)
		for i := range 50 {
			mustWriteFile(t, filepath.Join(dir, fmt.Sprintf("asset_%02d.json", i)), "{}\n")
		}
		mustWriteFile(t, filepath.Join(dir, "code.go"), "package p\n")
	}
	mustSymlink(t, filepath.Join(root, "dir_00", "code.go"), filepath.Join(root, "link.go"))
	mustSymlink(t, filepath.Join(root, "dir_00", "asset_00.json"), filepath.Join(root, "link.json"))

	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	sb := &sandbox{ctx: context.Background(), root: root, realRoot: realRoot}

	// 1. walkEntriesFilteredView matches exact code files on wildcard and literal paths.
	viewEntries, trunc, err := sb.walkEntriesFilteredView("**/*", 500, nil, supportsSymbolExtraction)
	if err != nil || trunc {
		t.Fatalf("walkEntriesFilteredView: trunc=%v err=%v", trunc, err)
	}
	if len(viewEntries) != 7 {
		t.Fatalf("walkEntriesFilteredView got %d entries, want 7: %+v", len(viewEntries), viewEntries)
	}
	for _, e := range viewEntries {
		if !supportsSymbolExtraction(e.rel) || !filepath.IsAbs(e.abs) {
			t.Fatalf("unexpected entry %+v", e)
		}
	}
	litReject, trunc, err := sb.walkEntriesFilteredView("dir_00/asset_00.json", 10, nil, supportsSymbolExtraction)
	if err != nil || trunc || len(litReject) != 0 {
		t.Fatalf("literal rejected allowView = (%+v, %v, %v), want empty", litReject, trunc, err)
	}
	litAccept, trunc, err := sb.walkEntriesFilteredView("dir_00/code.go", 10, nil, supportsSymbolExtraction)
	if err != nil || trunc || len(litAccept) != 1 || litAccept[0].rel != "dir_00/code.go" {
		t.Fatalf("literal accepted allowView = (%+v, %v, %v), want [dir_00/code.go]", litAccept, trunc, err)
	}

	// 2. walkEntriesFiltered passes immutable rel strings to allow under parallel walk
	// and avoids allocating abs for rejected files.
	var mu sync.Mutex
	var retained []string
	allowEntries, trunc, err := sb.walkEntriesFiltered("**/*", 500, nil, func(rel string) bool {
		mu.Lock()
		retained = append(retained, rel)
		mu.Unlock()
		return supportsSymbolExtraction(rel)
	})
	if err != nil || trunc {
		t.Fatalf("walkEntriesFiltered: trunc=%v err=%v", trunc, err)
	}
	if len(allowEntries) != len(viewEntries) {
		t.Fatalf("walkEntriesFiltered len=%d != walkEntriesFilteredView len=%d", len(allowEntries), len(viewEntries))
	}
	for i := range allowEntries {
		if allowEntries[i].rel != viewEntries[i].rel || allowEntries[i].abs != viewEntries[i].abs {
			t.Fatalf("mismatch at %d: allow=%+v view=%+v", i, allowEntries[i], viewEntries[i])
		}
	}
	if len(retained) != 308 {
		t.Fatalf("expected 308 retained allow strings, got %d", len(retained))
	}
	slices.Sort(retained)
	for i := 1; i < len(retained); i++ {
		if retained[i-1] == retained[i] {
			t.Fatalf("duplicate/aliased retained allow string %q", retained[i])
		}
	}

	// 3. Verify allowView allocates dramatically fewer objects than general allow
	// when most files are rejected (301 rejected .json vs 7 accepted .go).
	viewAllocs := testing.AllocsPerRun(5, func() {
		got, _, err := sb.walkEntriesFilteredView("**/*", 500, nil, supportsSymbolExtraction)
		if err != nil || len(got) != 7 {
			t.Fatalf("len=%d err=%v", len(got), err)
		}
	})
	allowAllocs := testing.AllocsPerRun(5, func() {
		got, _, err := sb.walkEntriesFiltered("**/*", 500, nil, supportsSymbolExtraction)
		if err != nil || len(got) != 7 {
			t.Fatalf("len=%d err=%v", len(got), err)
		}
	})
	if viewAllocs*3 > allowAllocs {
		t.Fatalf("expected walkEntriesFilteredView (%.0f allocs) to allocate >=3x fewer objects than walkEntriesFiltered (%.0f allocs)", viewAllocs, allowAllocs)
	}
}

func TestWalkMetadataChecksUsePinnedRoot(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("pinned root FD survives directory rename only on Linux")
	}
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	mustMkdirAll(t, filepath.Join(ws, "pkg"))
	mustMkdirAll(t, filepath.Join(outside, "extdir"))
	mustWriteFile(t, filepath.Join(ws, "pkg", "orig.go"), "package pkg\n")
	mustWriteFile(t, filepath.Join(outside, "extdir", "secret.go"), "package secret\n")

	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := safepath.OpenRoot(realWS)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer pinned.Close()

	sb := &sandbox{
		ctx:        context.Background(),
		root:       realWS,
		realRoot:   realWS,
		pinnedRoot: pinned,
		readOnly:   true,
	}

	// Swap workspace directory on disk with a symlink to outside after pinnedRoot is open.
	wsMoved := filepath.Join(base, "ws_moved")
	if err := os.Rename(realWS, wsMoved); err != nil {
		t.Fatalf("rename ws: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Remove(realWS)
		_ = os.Rename(wsMoved, realWS)
	})
	mustSymlink(t, outside, realWS)

	// walkLiteralEntry must NOT see external file through swapped workspace path.
	if entry, ok := sb.walkLiteralEntry(realWS, "extdir/secret.go", compiledGlobSet{}, nil, nil); ok {
		t.Fatalf("walkLiteralEntry leaked external file: %+v", entry)
	}
	// narrowWalkRoot must NOT accept external directory through swapped workspace path.
	if got, ok := sb.narrowWalkRoot(realWS, "extdir", compiledGlobSet{}); ok {
		t.Fatalf("narrowWalkRoot leaked external dir: %q", got)
	}
	// Original workspace literal file and static prefix still resolve via pinnedRoot.
	if entry, ok := sb.walkLiteralEntry(realWS, "pkg/orig.go", compiledGlobSet{}, nil, nil); !ok || entry.rel != "pkg/orig.go" {
		t.Fatalf("walkLiteralEntry(pkg/orig.go) = (%+v, %v), want ok", entry, ok)
	}
	if got, ok := sb.narrowWalkRoot(realWS, "pkg", compiledGlobSet{}); !ok || got != filepath.Join(realWS, "pkg") {
		t.Fatalf("narrowWalkRoot(pkg) = (%q, %v), want ok", got, ok)
	}
}

func TestStreamWalkDirEntries_NilSandboxRejectsSymlink(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	outsideDir := filepath.Join(base, "outside")
	mustMkdirAll(t, realDir)
	mustMkdirAll(t, outsideDir)
	mustWriteFile(t, filepath.Join(realDir, "ok.go"), "package real\n")
	mustWriteFile(t, filepath.Join(outsideDir, "secret.go"), "package outside\n")

	regFile := filepath.Join(base, "regular.txt")
	mustWriteFile(t, regFile, "not a dir\n")

	linkDir := filepath.Join(base, "link_dir")
	createSymlinkOrSkip(t, outsideDir, linkDir)

	var seenReal []string
	streamWalkDirEntries(nil, realDir, nil, func(nameBytes []byte, kind walkEntryKind) bool {
		if kind == walkEntryRegular {
			seenReal = append(seenReal, string(nameBytes))
		}
		return true
	})
	if len(seenReal) != 1 || seenReal[0] != "ok.go" {
		t.Fatalf("streamWalkDirEntries(nil, realDir) = %v, want [ok.go]", seenReal)
	}

	leaked := 0
	streamWalkDirEntries(nil, linkDir, nil, func(_ []byte, _ walkEntryKind) bool {
		leaked++
		return true
	})
	if leaked != 0 {
		t.Fatalf("streamWalkDirEntries(nil, symlink dir) yielded %d entries, want 0", leaked)
	}

	regYielded := 0
	streamWalkDirEntries(nil, regFile, nil, func(_ []byte, _ walkEntryKind) bool {
		regYielded++
		return true
	})
	if regYielded != 0 {
		t.Fatalf("streamWalkDirEntries(nil, regular file) yielded %d entries, want 0", regYielded)
	}
}

