package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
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
			sort.Strings(got.AllFiles)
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

	sort.Strings(scanned)
	want := []string{"inlink.go", "workspace.go"}
	if strings.Join(scanned, ",") != strings.Join(want, ",") {
		t.Fatalf("scanFilesParallel scanned %v, want %v", scanned, want)
	}
}
