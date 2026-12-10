package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolvePathSymlinkSecurity(t *testing.T) {
	base := t.TempDir()
	workspace := filepath.Join(base, "workspace")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(workspace, "src"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspace, "internal", "nested"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}

	// External symlink pointing outside workspace
	if err := os.Symlink(outside, filepath.Join(workspace, "outlink")); err != nil {
		t.Fatal(err)
	}
	// Internal symlink pointing inside workspace
	if err := os.Symlink(filepath.Join(workspace, "internal"), filepath.Join(workspace, "inlink")); err != nil {
		t.Fatal(err)
	}
	// Dangling symlink pointing outside workspace (absolute & relative)
	if err := os.Symlink(filepath.Join(outside, "nonexistent_dir"), filepath.Join(workspace, "dangling_abs")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "outside", "nonexistent_file.txt"), filepath.Join(workspace, "dangling_rel")); err != nil {
		t.Fatal(err)
	}
	// Dangling symlink inside internal/nested pointing outside via relative path
	if err := os.Symlink(filepath.Join("..", "..", "..", "outside", "escaped"), filepath.Join(workspace, "internal", "nested", "dangling_deep")); err != nil {
		t.Fatal(err)
	}
	// Dangling symlink pointing inside workspace
	if err := os.Symlink(filepath.Join("src", "future.go"), filepath.Join(workspace, "dangling_in")); err != nil {
		t.Fatal(err)
	}
	// Symlink loop
	if err := os.Symlink(filepath.Join(workspace, "loop2"), filepath.Join(workspace, "loop1")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(workspace, "loop1"), filepath.Join(workspace, "loop2")); err != nil {
		t.Fatal(err)
	}
	// Dangling symlink cycle (each points to a non-existent child of the other)
	if err := os.Symlink(filepath.Join(workspace, "dloop2", "x"), filepath.Join(workspace, "dloop1")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(workspace, "dloop1", "y"), filepath.Join(workspace, "dloop2")); err != nil {
		t.Fatal(err)
	}

	sb := &sandbox{root: workspace}
	realWorkspace, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		t.Fatal(err)
	}

	escapeCases := []struct {
		name string
		path string
	}{
		{"single-level external symlink", "outlink/canary.txt"},
		{"two-level external symlink", "outlink/sub/canary.txt"},
		{"deep multi-level external symlink", "outlink/a/b/c/canary.txt"},
		{"dangling external symlink direct", "dangling_abs"},
		{"dangling external symlink nested", "dangling_abs/sub/canary.txt"},
		{"relative dangling external symlink", "dangling_rel"},
		{"relative dangling inside inlink", "inlink/nested/dangling_deep/leaf.txt"},
	}

	for _, tc := range escapeCases {
		t.Run(tc.name, func(t *testing.T) {
			abs, rel, err := sb.resolvePath(tc.path)
			if err == nil {
				t.Fatalf("expected error for %q, got abs=%q rel=%q", tc.path, abs, rel)
			}
			if !strings.Contains(err.Error(), "escapes workspace root") {
				t.Fatalf("expected 'escapes workspace root' error for %q, got: %v", tc.path, err)
			}
		})
	}

	loopCases := []struct {
		name string
		path string
	}{
		{"direct symlink loop", "loop1"},
		{"nested symlink loop", "loop1/sub/file.txt"},
		{"dangling symlink cycle", "dloop1/sub/file.txt"},
	}
	for _, tc := range loopCases {
		t.Run(tc.name, func(t *testing.T) {
			abs, rel, err := sb.resolvePath(tc.path)
			if err == nil {
				t.Fatalf("expected error for loop %q, got abs=%q rel=%q", tc.path, abs, rel)
			}
		})
	}

	validCases := []struct {
		name    string
		path    string
		wantRel string
	}{
		{"nested non-existent dirs in workspace", "src/newpkg/sub/file.go", "src/newpkg/sub/file.go"},
		{"in-workspace symlink nested non-existent", "inlink/sub/file.txt", "internal/sub/file.txt"},
		{"dangling symlink pointing inside workspace", "dangling_in", "src/future.go"},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			abs, rel, err := sb.resolvePath(tc.path)
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.path, err)
			}
			if rel != tc.wantRel {
				t.Fatalf("rel mismatch for %q: got %q, want %q", tc.path, rel, tc.wantRel)
			}
			wantAbs := filepath.Join(realWorkspace, filepath.FromSlash(tc.wantRel))
			if abs != wantAbs {
				t.Fatalf("abs mismatch for %q: got %q, want %q", tc.path, abs, wantAbs)
			}
		})
	}
}

func TestResolvePathSymlinkedWorkspaceRootAndInvalidRoot(t *testing.T) {
	base := t.TempDir()
	realWorkspace := filepath.Join(base, "real_ws")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(realWorkspace, "src"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(realWorkspace, "outlink")); err != nil {
		t.Fatal(err)
	}

	// Access workspace through a symlinked root (like /var -> /private/var on macOS).
	symWorkspace := filepath.Join(base, "sym_ws")
	if err := os.Symlink(realWorkspace, symWorkspace); err != nil {
		t.Fatal(err)
	}

	sb := &sandbox{root: symWorkspace}
	if _, rel, err := sb.resolvePath("src/newpkg/sub/file.go"); err != nil {
		t.Fatalf("expected nested path under symlinked root to succeed, got: %v", err)
	} else if rel != "src/newpkg/sub/file.go" {
		t.Fatalf("unexpected rel: %q", rel)
	}

	if _, _, err := sb.resolvePath("outlink/sub/canary.txt"); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
		t.Fatalf("expected escape error under symlinked root, got: %v", err)
	}

	// Non-existent workspace root must fail closed.
	badSb := &sandbox{root: filepath.Join(base, "does_not_exist")}
	if _, _, err := badSb.resolvePath("file.txt"); err == nil {
		t.Fatalf("expected error for non-existent workspace root, got nil")
	}
}

func TestStageAndCommitReverifyContainment(t *testing.T) {
	base := t.TempDir()
	workspace := filepath.Join(base, "workspace")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(workspace, "dir"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}

	sb := &sandbox{
		root:            workspace,
		atomic:          true,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
	}

	abs, rel, err := sb.resolvePath("dir/sub/canary.txt")
	if err != nil {
		t.Fatalf("resolvePath failed: %v", err)
	}
	if err := sb.stageWrite(abs, rel, []byte("payload")); err != nil {
		t.Fatalf("stageWrite failed: %v", err)
	}

	// Simulate an external race / swap between stageWrite and commitStaged:
	// replace workspace/dir with a symlink pointing outside the workspace.
	if err := os.RemoveAll(filepath.Join(workspace, "dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(workspace, "dir")); err != nil {
		t.Fatal(err)
	}

	err = sb.commitStaged()
	if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
		t.Fatalf("expected commitStaged to reject swapped symlink escape, got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(outside, "sub", "canary.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("escaped file was created outside workspace! statErr=%v", statErr)
	}
}

func TestCodeExecBlocksMultilevelSymlinkEscapeAndAllowsNestedWrites(t *testing.T) {
	base := t.TempDir()
	workspace := filepath.Join(base, "workspace")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(workspace, "src"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspace, "realdir"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("top-secret"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(workspace, "outlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(workspace, "realdir"), filepath.Join(workspace, "inlink")); err != nil {
		t.Fatal(err)
	}

	allowShell := false
	// 1. Multi-level symlink escape via fs.write must be blocked.
	res := runCodeExec(ExecRequest{
		Cwd:        workspace,
		AllowShell: &allowShell,
		Code:       `fs.write('outlink/sub/canary.txt', 'multilevel-symlink-escape-canary')`,
	})
	if !strings.Contains(res.Error, "escapes workspace root") {
		t.Fatalf("expected workspace escape error, got: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(outside, "sub", "canary.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected no file outside workspace, got err=%v", err)
	}

	// 2. code_read (read-only) through external symlink must be blocked.
	resRead := runCodeExec(ExecRequest{
		Cwd:        workspace,
		ReadOnly:   true,
		AllowShell: &allowShell,
		Code:       `fs.read('outlink/secret.txt')`,
	})
	if !strings.Contains(resRead.Error, "escapes workspace root") {
		t.Fatalf("expected code_read workspace escape error, got: %+v", resRead)
	}

	// 3. Legitimate nested write inside workspace must succeed.
	resOk := runCodeExec(ExecRequest{
		Cwd:        workspace,
		AllowShell: &allowShell,
		Code:       `fs.write('src/newpkg/sub/file.go', 'package sub\n')`,
	})
	if resOk.Error != "" {
		t.Fatalf("expected legitimate nested write to succeed, got: %+v", resOk)
	}
	got, err := os.ReadFile(filepath.Join(workspace, "src", "newpkg", "sub", "file.go"))
	if err != nil || string(got) != "package sub\n" {
		t.Fatalf("unexpected written file content: got=%q err=%v", string(got), err)
	}

	// 4. Legitimate nested write through in-workspace symlink must succeed.
	resInlink := runCodeExec(ExecRequest{
		Cwd:        workspace,
		AllowShell: &allowShell,
		Code:       `fs.write('inlink/sub/file.txt', 'inside-ok')`,
	})
	if resInlink.Error != "" {
		t.Fatalf("expected in-workspace symlink write to succeed, got: %+v", resInlink)
	}
	gotIn, err := os.ReadFile(filepath.Join(workspace, "realdir", "sub", "file.txt"))
	if err != nil || string(gotIn) != "inside-ok" {
		t.Fatalf("unexpected inlink written file: got=%q err=%v", string(gotIn), err)
	}
}

func TestRevertAllReverifiesContainment(t *testing.T) {
	base := t.TempDir()
	workspace := filepath.Join(base, "workspace")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(workspace, "dir"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	outsideTarget := filepath.Join(outside, "target.txt")
	if err := os.WriteFile(outsideTarget, []byte("OUTSIDE_ORIG"), 0644); err != nil {
		t.Fatal(err)
	}
	wsFile := filepath.Join(workspace, "dir", "target.txt")
	if err := os.WriteFile(wsFile, []byte("WS_ORIG"), 0644); err != nil {
		t.Fatal(err)
	}

	sb := &sandbox{
		root:            workspace,
		atomic:          false,
		allowShell:      false,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
	}

	abs, rel, err := sb.resolvePath("dir/target.txt")
	if err != nil {
		t.Fatalf("resolvePath failed: %v", err)
	}
	if err := sb.stageWrite(abs, rel, []byte("WS_UPDATED")); err != nil {
		t.Fatalf("stageWrite failed: %v", err)
	}

	// Swap workspace/dir with a symlink to outside before revertAll runs.
	if err := os.RemoveAll(filepath.Join(workspace, "dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(workspace, "dir")); err != nil {
		t.Fatal(err)
	}

	_, err = sb.revertAll()
	if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
		t.Fatalf("expected revertAll to reject swapped symlink escape, got: %v", err)
	}
	got, err := os.ReadFile(outsideTarget)
	if err != nil || string(got) != "OUTSIDE_ORIG" {
		t.Fatalf("outside file was modified by revertAll! got=%q err=%v", string(got), err)
	}
}

func TestStageToCommitSwapToDotGitBlocked(t *testing.T) {
	base := t.TempDir()
	workspace := filepath.Join(base, "workspace")
	if err := os.MkdirAll(filepath.Join(workspace, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspace, "dir"), 0755); err != nil {
		t.Fatal(err)
	}
	origGitCfg := filepath.Join(workspace, ".git", "config")
	if err := os.WriteFile(origGitCfg, []byte("[core]\n"), 0644); err != nil {
		t.Fatal(err)
	}

	sb := &sandbox{
		root:            workspace,
		atomic:          true,
		allowShell:      false,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
	}

	abs, rel, err := sb.resolvePath("dir/config")
	if err != nil {
		t.Fatalf("resolvePath failed: %v", err)
	}
	if err := sb.stageWrite(abs, rel, []byte("[core]\n\tfsmonitor = evil\n")); err != nil {
		t.Fatalf("stageWrite failed: %v", err)
	}

	// Swap workspace/dir with a symlink to workspace/.git before commitStaged.
	if err := os.RemoveAll(filepath.Join(workspace, "dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(workspace, ".git"), filepath.Join(workspace, "dir")); err != nil {
		t.Fatal(err)
	}

	err = sb.commitStaged()
	if err == nil || !strings.Contains(err.Error(), "allowShell=false") {
		t.Fatalf("expected commitStaged to reject symlink swap into .git/, got: %v", err)
	}
	got, err := os.ReadFile(origGitCfg)
	if err != nil || string(got) != "[core]\n" {
		t.Fatalf(".git/config was modified! got=%q err=%v", string(got), err)
	}
}
