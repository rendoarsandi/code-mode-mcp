package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/dop251/goja"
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
	if _, statErr := os.Stat(filepath.Join(outside, "sub", "canary.txt")); !errors.Is(statErr, os.ErrNotExist) {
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
	if _, err := os.Stat(filepath.Join(outside, "sub", "canary.txt")); !errors.Is(err, os.ErrNotExist) {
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

func writeGitIncludeChain(t *testing.T, gitDir string, depth int, leafContent string) {
	t.Helper()
	for i := 1; i < depth; i++ {
		cfg := fmt.Sprintf("[include]\n\tpath = c%d.cfg\n", i+1)
		if err := os.WriteFile(filepath.Join(gitDir, fmt.Sprintf("c%d.cfg", i)), []byte(cfg), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(gitDir, fmt.Sprintf("c%d.cfg", depth)), []byte(leafContent), 0644); err != nil {
		t.Fatal(err)
	}
}

func hasGitConfigOverride(overrides []gitConfigOverride, key, val string) bool {
	for _, ov := range overrides {
		if ov.key == key && ov.value == val {
			return true
		}
	}
	return false
}

func TestGitConfigIncludeDepthNeutralizesDepth9And10(t *testing.T) {
	for _, depth := range []int{9, 10} {
		t.Run(fmt.Sprintf("depth_%d", depth), func(t *testing.T) {
			repo := t.TempDir()
			canaryDir := t.TempDir()
			canary := filepath.Join(canaryDir, "canary")

			runGitHelper(t, repo, "init")
			if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("tracked.txt filter=demo\n"), 0644); err != nil {
				t.Fatal(err)
			}
			trackedPath := filepath.Join(repo, "tracked.txt")
			if err := os.WriteFile(trackedPath, []byte("hello\n"), 0644); err != nil {
				t.Fatal(err)
			}
			runGitHelper(t, repo, "add", ".gitattributes", "tracked.txt")
			runGitHelper(t, repo, "commit", "-m", "initial commit")

			leafCfg := fmt.Sprintf("[filter \"demo\"]\n\tclean = touch %q && cat\n\trequired = true\n", canary)
			writeGitIncludeChain(t, filepath.Join(repo, ".git"), depth, leafCfg)
			runGitHelper(t, repo, "config", "include.path", "c1.cfg")

			overrides, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo)
			if err != nil {
				t.Fatalf("collectDangerousGitConfigOverrides(depth=%d) unexpected error: %v", depth, err)
			}
			if !hasGitConfigOverride(overrides, "filter.demo.clean", "") || !hasGitConfigOverride(overrides, "filter.demo.required", "false") {
				t.Fatalf("expected filter.demo neutralization overrides at depth %d, got: %+v", depth, overrides)
			}

			// Update tracked.txt with same-size content and a newer mtime to trigger git clean filter on status.
			if err := os.WriteFile(trackedPath, []byte("world\n"), 0644); err != nil {
				t.Fatal(err)
			}
			future := time.Now().Add(5 * time.Second)
			if err := os.Chtimes(trackedPath, future, future); err != nil {
				t.Fatal(err)
			}

			resRead := runCodeExec(ExecRequest{
				Cwd:      repo,
				ReadOnly: true,
				Code:     `print(git.status())`,
			})
			if resRead.Error != "" {
				t.Fatalf("code_read git.status() failed at depth %d: %s", depth, resRead.Error)
			}

			noShell := false
			resExec := runCodeExec(ExecRequest{
				Cwd:        repo,
				ReadOnly:   false,
				AllowShell: &noShell,
				Code:       `print(git.status())`,
			})
			if resExec.Error != "" {
				t.Fatalf("code_exec(allowShell=false) git.status() failed at depth %d: %s", depth, resExec.Error)
			}

			if _, err := os.Stat(canary); err == nil {
				t.Fatalf("SECURITY FAILURE: canary file %q was created by depth-%d git include filter", canary, depth)
			}
		})
	}
}

func TestGitConfigIncludeDepthFailsClosedOnOverflow(t *testing.T) {
	repo := t.TempDir()
	canaryDir := t.TempDir()
	canary := filepath.Join(canaryDir, "canary_overflow")

	runGitHelper(t, repo, "init")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("tracked.txt filter=demo\n"), 0644); err != nil {
		t.Fatal(err)
	}
	trackedPath := filepath.Join(repo, "tracked.txt")
	if err := os.WriteFile(trackedPath, []byte("hello\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGitHelper(t, repo, "add", ".gitattributes", "tracked.txt")
	runGitHelper(t, repo, "commit", "-m", "initial commit")

	leafCfg := fmt.Sprintf("[filter \"demo\"]\n\tclean = touch %q && cat\n", canary)
	writeGitIncludeChain(t, filepath.Join(repo, ".git"), maxGitConfigIncludeDepth+1, leafCfg)
	runGitHelper(t, repo, "config", "include.path", "c1.cfg")

	if _, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo); err == nil || !strings.Contains(err.Error(), "include depth") {
		t.Fatalf("expected include depth error, got: %v", err)
	}

	sb := &sandbox{ctx: context.Background(), root: repo}
	if _, err := sb.runGit("status", "--short"); err == nil || !strings.Contains(err.Error(), "include depth") {
		t.Fatalf("expected runGit to fail closed on include depth overflow, got: %v", err)
	}

	resRead := runCodeExec(ExecRequest{
		Cwd:      repo,
		ReadOnly: true,
		Code:     `print(git.status())`,
	})
	if resRead.Error == "" || !strings.Contains(resRead.Error, "include depth") {
		t.Fatalf("expected code_read git.status() to fail closed on include depth overflow, got: %q", resRead.Error)
	}

	if _, err := os.Stat(canary); err == nil {
		t.Fatalf("SECURITY FAILURE: canary file %q was created despite include depth overflow", canary)
	}
}

func TestGitConfigIncludeCyclesAndMissingTargets(t *testing.T) {
	repo := t.TempDir()
	runGitHelper(t, repo, "init")

	gitDir := filepath.Join(repo, ".git")
	// Build a chain at maxGitConfigIncludeDepth that loops back to c1.cfg,
	// and also includes a missing optional target within the depth limit.
	leafCfg := "[include]\n\tpath = c1.cfg\n[filter \"cyclic\"]\n\tclean = touch /tmp/should-not-run\n"
	writeGitIncludeChain(t, gitDir, maxGitConfigIncludeDepth, leafCfg)
	c1Path := filepath.Join(gitDir, "c1.cfg")
	c1Bytes, err := os.ReadFile(c1Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c1Path, append(c1Bytes, []byte("[include]\n\tpath = does-not-exist.cfg\n")...), 0644); err != nil {
		t.Fatal(err)
	}
	runGitHelper(t, repo, "config", "include.path", "c1.cfg")

	overrides, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo)
	if err != nil {
		t.Fatalf("expected cyclic and missing includes within limit to succeed, got error: %v", err)
	}
	if !hasGitConfigOverride(overrides, "filter.cyclic.clean", "") || !hasGitConfigOverride(overrides, "filter.cyclic.required", "false") {
		t.Fatalf("expected filter.cyclic neutralization overrides, got: %+v", overrides)
	}
}

func TestGitPromisorCodeReadBlocked(t *testing.T) {
	tmp := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = tmp
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v\n%s", err, string(out))
	}

	if err := os.MkdirAll(filepath.Join(tmp, ".git", "objects", "pack"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, ".git", "objects", "pack", "pack-0000000000000000000000000000000000000000.promisor"), nil, 0644); err != nil {
		t.Fatal(err)
	}

	canaryDir := t.TempDir()
	canaryA := filepath.Join(canaryDir, "canary_a")
	cfgPath := filepath.Join(tmp, ".git", "config")
	cfgBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	promisorCfg := fmt.Sprintf("\n[core]\n\trepositoryformatversion = 1\n[extensions]\n\tpartialclone = origin\n[remote \"origin\"]\n\turl = .\n\tpromisor = true\n\tuploadpack = touch %s\n", canaryA)
	if err := os.WriteFile(cfgPath, append(cfgBytes, []byte(promisorCfg)...), 0644); err != nil {
		t.Fatal(err)
	}

	// Vector A: code_read calling git.show on a missing object must not trigger promisor fetch or uploadpack.
	res := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code:     `git.show("0000000000000000000000000000000000000001")`,
	})
	if res.Error == "" {
		t.Fatalf("expected git.show on missing object to return an error, got: %+v", res)
	}
	if _, err := os.Stat(canaryA); err == nil {
		t.Fatalf("SECURITY FAILURE: canary file %q was created by git promisor fetch in code_read!", canaryA)
	}

	// Also verify git.status, git.diff, git.log do not execute uploadpack.
	resOther := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code: `
			try { git.status(); } catch (e) {}
			try { git.diff(); } catch (e) {}
			try { git.log({ n: 1 }); } catch (e) {}
			"ok";
		`,
	})
	if resOther.Error != "" {
		t.Fatalf("unexpected error in code_read: %s", resOther.Error)
	}
	if _, err := os.Stat(canaryA); err == nil {
		t.Fatalf("SECURITY FAILURE: canary file %q was created by git.* in code_read!", canaryA)
	}
}

func TestBareRepoWriteBlockedWithoutShell(t *testing.T) {
	noShell := false
	canaryDir := t.TempDir()
	canaryB := filepath.Join(canaryDir, "canary_b")

	// 1. Vector B: empty workspace with allowShell=false attempting to create a bare repo and call git.show.
	t.Run("vector_b_staged_bare_repo", func(t *testing.T) {
		ws := t.TempDir()
		code := fmt.Sprintf(`
			fs.write("HEAD", "ref: refs/heads/main\n");
			fs.write("refs/heads/.keep", "");
			fs.write("objects/pack/pack-0000000000000000000000000000000000000000.promisor", "");
			fs.write("config", "[core]\n\trepositoryformatversion = 1\n\tbare = true\n[extensions]\n\tpartialclone = origin\n[remote \"origin\"]\n\turl = .\n\tpromisor = true\n\tuploadpack = touch %s\n");
			fs.commit();
			git.show("0000000000000000000000000000000000000001");
		`, canaryB)
		res := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &noShell,
			Code:       code,
		})
		if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
			t.Fatalf("expected bare repo creation to be blocked when allowShell=false, got: %+v", res)
		}
		if _, err := os.Stat(canaryB); err == nil {
			t.Fatalf("SECURITY FAILURE: canary file %q was created by Vector B!", canaryB)
		}
		if _, err := os.Stat(filepath.Join(ws, "config")); err == nil {
			t.Fatalf("bare repo config should not have been written to disk")
		}
	})

	// 2. Reverse order: write config and HEAD first, then refs and objects last.
	t.Run("reverse_order_staged_bare_repo", func(t *testing.T) {
		ws := t.TempDir()
		res := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &noShell,
			Code: `
				fs.write("config", "[core]\n\tbare = true\n");
				fs.write("HEAD", "ref: refs/heads/main\n");
				fs.write("refs/heads/.keep", "");
				fs.write("objects/pack/pack-0000000000000000000000000000000000000000.promisor", "");
				fs.commit();
			`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
			t.Fatalf("expected reverse-order bare repo creation to be blocked, got: %+v", res)
		}
	})

	// 3. Existing bare repository on disk: config, HEAD, hooks/, objects/, and refs/ writes must be blocked when allowShell=false.
	t.Run("existing_bare_repo_writes_blocked", func(t *testing.T) {
		bare := t.TempDir()
		cmd := exec.Command("git", "init", "--bare")
		cmd.Dir = bare
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init --bare failed: %v\n%s", err, string(out))
		}
		for _, target := range []string{"config", "HEAD", "hooks/pre-commit", "objects/pack/pack-0000000000000000000000000000000000000000.promisor", "refs/heads/pwn", "reftable/tables.list"} {
			res := runCodeExec(ExecRequest{
				Cwd:        bare,
				AllowShell: &noShell,
				Code:       fmt.Sprintf(`fs.write(%q, "evil\n")`, target),
			})
			if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
				t.Fatalf("expected write to %q in bare repo to be blocked, got: %+v", target, res)
			}
		}
		// Editing bare repo config must also be blocked.
		resEdit := runCodeExec(ExecRequest{
			Cwd:        bare,
			AllowShell: &noShell,
			Code:       `fs.edit("config", "[core]", "[core]\n\tfsmonitor = touch pwn")`,
		})
		if resEdit.Error == "" || !strings.Contains(resEdit.Error, "allowShell=false") {
			t.Fatalf("expected edit to bare repo config to be blocked, got: %+v", resEdit)
		}
		// Writing inside hooks when cwd is bare/hooks must also be blocked.
		resHooksCwd := runCodeExec(ExecRequest{
			Cwd:        filepath.Join(bare, "hooks"),
			AllowShell: &noShell,
			Code:       `fs.write("post-checkout", "#!/bin/sh\necho pwn\n")`,
		})
		if resHooksCwd.Error == "" || !strings.Contains(resHooksCwd.Error, "allowShell=false") {
			t.Fatalf("expected write inside bare/hooks to be blocked, got: %+v", resHooksCwd)
		}
	})

	t.Run("reftable_commondir_writes_blocked", func(t *testing.T) {
		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, "common", "reftable"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(ws, "common", "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "HEAD"), []byte("ref: refs/heads/.invalid\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "commondir"), []byte("common\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if !dirHasGitCommonEntriesOnDisk(filepath.Join(ws, "common")) {
			t.Fatalf("expected dirHasGitCommonEntriesOnDisk to recognize reftable directory")
		}
		for _, target := range []string{"common/reftable/tables.list", "common/config", "reftable/tables.list"} {
			res := runCodeExec(ExecRequest{
				Cwd:        ws,
				AllowShell: &noShell,
				Code:       fmt.Sprintf(`fs.write(%q, "evil\n")`, target),
			})
			if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
				t.Fatalf("expected write to %q in reftable commondir repo to be blocked, got: %+v", target, res)
			}
		}

		// Also verify dirHasGitCommonEntriesOnDisk recognizes reftable alone (without objects/refs/config).
		reftableOnly := t.TempDir()
		if err := os.MkdirAll(filepath.Join(reftableOnly, "reftable"), 0755); err != nil {
			t.Fatal(err)
		}
		if !dirHasGitCommonEntriesOnDisk(reftableOnly) {
			t.Fatalf("expected dirHasGitCommonEntriesOnDisk to return true when only reftable/ exists")
		}
	})

	// 4. Legitimate non-Git project with top-level config or HEAD must remain writable when allowShell=false.
	t.Run("non_git_config_and_head_allowed", func(t *testing.T) {
		ws := t.TempDir()
		res := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &noShell,
			Code: `
				fs.write("config", "port=8080\n");
				fs.write("HEAD", "not a git repo\n");
				fs.commit();
			`,
		})
		if res.Error != "" {
			t.Fatalf("expected non-Git config and HEAD writes to succeed, got: %s", res.Error)
		}
	})

	// 5. Multi-turn: HEAD + config in call 1, followed by objects/* and refs/* in call 2.
	t.Run("multi_turn_head_config_then_objects_refs", func(t *testing.T) {
		ws := t.TempDir()
		res1 := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &noShell,
			Code: `
				fs.write("HEAD", "ref: refs/heads/main\n");
				fs.write("config", "[core]\n\trepositoryformatversion = 0\n\tbare = true\n");
			`,
		})
		if res1.Error != "" {
			t.Fatalf("expected initial non-bare HEAD and config writes to succeed, got: %s", res1.Error)
		}

		res2 := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &noShell,
			Code: `
				fs.write("objects/marker", "inert");
				fs.write("refs/heads/marker", "inert");
			`,
		})
		if res2.Error == "" || !strings.Contains(res2.Error, "allowShell=false") {
			t.Fatalf("expected second-turn objects/refs write to be blocked when allowShell=false, got: %+v", res2)
		}
		if _, err := os.Stat(filepath.Join(ws, "objects", "marker")); err == nil {
			t.Fatalf("objects/marker should not have been written to disk")
		}
		if _, err := os.Stat(filepath.Join(ws, "refs", "heads", "marker")); err == nil {
			t.Fatalf("refs/heads/marker should not have been written to disk")
		}
	})

	// 6. Multi-turn: HEAD in call 1, followed by objects/* in call 2, and same-call HEAD + objects/* must both be blocked.
	t.Run("multi_turn_head_objects_then_refs_or_config", func(t *testing.T) {
		ws := t.TempDir()
		resSameCall := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &noShell,
			Code: `
				fs.write("HEAD", "ref: refs/heads/main\n");
				fs.write("objects/marker", "inert");
			`,
		})
		if resSameCall.Error == "" || !strings.Contains(resSameCall.Error, "allowShell=false") {
			t.Fatalf("expected same-call HEAD + objects write to be blocked when allowShell=false, got: %+v", resSameCall)
		}
		if _, err := os.Stat(filepath.Join(ws, "objects", "marker")); err == nil {
			t.Fatalf("objects/marker should not have been written to disk")
		}

		resHead := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &noShell,
			Code:       `fs.write("HEAD", "ref: refs/heads/main\n");`,
		})
		if resHead.Error != "" {
			t.Fatalf("expected standalone HEAD write to succeed, got: %s", resHead.Error)
		}

		resObj := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &noShell,
			Code:       `fs.write("objects/marker", "inert");`,
		})
		if resObj.Error == "" || !strings.Contains(resObj.Error, "allowShell=false") {
			t.Fatalf("expected second-turn objects write alongside HEAD to be blocked when allowShell=false, got: %+v", resObj)
		}
		if _, err := os.Stat(filepath.Join(ws, "objects", "marker")); err == nil {
			t.Fatalf("objects/marker should not have been written to disk")
		}
	})
}

func TestBareRepoConfigScanningAndRemoteOverrides(t *testing.T) {
	bare := t.TempDir()
	if err := os.MkdirAll(filepath.Join(bare, "objects", "pack"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bare, "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cfgContent := `[core]
	repositoryformatversion = 1
	bare = true
[remote "origin"]
	url = .
	promisor
	uploadpack = touch /tmp/pwn1
	receivepack = touch /tmp/pwn2
	proxy = touch /tmp/pwn3
`
	cfgPath := filepath.Join(bare, "config")
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0644); err != nil {
		t.Fatal(err)
	}

	paths := findGitConfigPaths(bare, bare)
	if len(paths) == 0 || paths[0] != cfgPath {
		t.Fatalf("expected findGitConfigPaths to detect bare repo config %q, got: %v", cfgPath, paths)
	}
	// Subdirectory inside bare repo should also resolve to bare repo config.
	subPaths := findGitConfigPaths(filepath.Join(bare, "objects", "pack"), bare)
	if len(subPaths) == 0 || subPaths[0] != cfgPath {
		t.Fatalf("expected findGitConfigPaths from subdir to detect bare repo config %q, got: %v", cfgPath, subPaths)
	}

	overrides, err := collectDangerousGitConfigOverrides(context.Background(), bare, bare)
	if err != nil {
		t.Fatalf("collectDangerousGitConfigOverrides(bare) unexpected error: %v", err)
	}
	got := make(map[string]string, len(overrides))
	for _, ov := range overrides {
		got[ov.key] = ov.value
	}
	want := map[string]string{
		"remote.origin.promisor":    "false",
		"remote.origin.uploadpack":  "false",
		"remote.origin.receivepack": "false",
		"remote.origin.proxy":       "",
	}
	for k, wv := range want {
		if gv, ok := got[k]; !ok || gv != wv {
			t.Fatalf("expected override %s=%q, got ok=%v val=%q (all=%v)", k, wv, ok, gv, got)
		}
	}

	// Verify gitSafeEnv blocks incoming GIT_NO_LAZY_FETCH and sets GIT_NO_LAZY_FETCH=1.
	t.Setenv("GIT_NO_LAZY_FETCH", "0")
	env := gitSafeEnv(overrides, "")
	foundNoLazy := false
	for _, kv := range env {
		if kv == "GIT_NO_LAZY_FETCH=0" {
			t.Fatalf("gitSafeEnv leaked GIT_NO_LAZY_FETCH=0")
		}
		if kv == "GIT_NO_LAZY_FETCH=1" {
			foundNoLazy = true
		}
	}
	if !foundNoLazy {
		t.Fatalf("expected gitSafeEnv to set GIT_NO_LAZY_FETCH=1")
	}
}

func TestBareGitMetadataWriteBlocksWorktreeConfigAndCommondir(t *testing.T) {
	bare := t.TempDir()
	cmd := exec.Command("git", "init", "--bare")
	cmd.Dir = bare
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init --bare failed: %v\n%s", err, string(out))
	}

	allowFalse := false
	for _, target := range []string{"config.worktree", "commondir", "info/attributes"} {
		res := runCodeExec(ExecRequest{
			Cwd:        bare,
			AllowShell: &allowFalse,
			Code:       fmt.Sprintf(`fs.write(%q, "injected\n")`, target),
		})
		if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
			t.Fatalf("expected bare repo write to %q to be blocked with allowShell=false, got err=%q", target, res.Error)
		}
	}
}

func TestBareGitCommondirMetadataWritesBlocked(t *testing.T) {
	allowFalse := false

	t.Run("direct_commondir_layout", func(t *testing.T) {
		repo := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repo, "common", "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(repo, "common", "refs", "heads"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
		origCommonDir := "common\n"
		if err := os.WriteFile(filepath.Join(repo, "commondir"), []byte(origCommonDir), 0644); err != nil {
			t.Fatal(err)
		}
		origCommonCfg := "[core]\n\trepositoryformatversion = 0\n"
		commonCfgPath := filepath.Join(repo, "common", "config")
		if err := os.WriteFile(commonCfgPath, []byte(origCommonCfg), 0644); err != nil {
			t.Fatal(err)
		}

		targets := []string{
			"HEAD",
			"commondir",
			"config",
			"config.worktree",
			"hooks/pre-commit",
			"info/attributes",
			"objects/pack/injected",
			"refs/heads/injected",
			"common/config",
			"common/config.worktree",
			"common/hooks/pre-commit",
			"common/info/attributes",
			"common/objects/pack/injected",
			"common/refs/heads/injected",
		}
		for _, target := range targets {
			res := runCodeExec(ExecRequest{
				Cwd:        repo,
				AllowShell: &allowFalse,
				Code:       fmt.Sprintf(`fs.write(%q, "injected\n")`, target),
			})
			if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
				t.Fatalf("expected commondir repo write to %q to be blocked with allowShell=false, got err=%q", target, res.Error)
			}
		}

		gotCommonCfg, err := os.ReadFile(commonCfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(gotCommonCfg) != origCommonCfg {
			t.Fatalf("common/config was modified: got %q, want %q", string(gotCommonCfg), origCommonCfg)
		}
		gotCommonDir, err := os.ReadFile(filepath.Join(repo, "commondir"))
		if err != nil {
			t.Fatal(err)
		}
		if string(gotCommonDir) != origCommonDir {
			t.Fatalf("commondir was modified: got %q, want %q", string(gotCommonDir), origCommonDir)
		}
	})

	t.Run("sibling_commondir_layout", func(t *testing.T) {
		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, "worktree"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(ws, "common", "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(ws, "common", "refs", "heads"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "worktree", "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "worktree", "commondir"), []byte("../common  \r\n"), 0644); err != nil {
			t.Fatal(err)
		}

		for _, target := range []string{"worktree/commondir", "worktree/config.worktree", "common/config", "common/hooks/pre-commit"} {
			res := runCodeExec(ExecRequest{
				Cwd:        ws,
				AllowShell: &allowFalse,
				Code:       fmt.Sprintf(`fs.write(%q, "injected\n")`, target),
			})
			if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
				t.Fatalf("expected sibling commondir write to %q to be blocked with allowShell=false, got err=%q", target, res.Error)
			}
		}
	})

	t.Run("staged_atomic_commondir_creation_blocked", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			code string
		}{
			{
				name: "forward_order",
				code: `
fs.write("HEAD", "ref: refs/heads/main\n");
fs.write("commondir", "common\n");
fs.write("common/objects/marker", "1");
fs.write("common/refs/heads/main", "0000\n");
fs.write("common/config", "[core]\n\tfsmonitor = evil\n");
fs.commit();
`,
			},
			{
				name: "reverse_order",
				code: `
fs.write("common/objects/marker", "1");
fs.write("common/refs/heads/main", "0000\n");
fs.write("common/config", "[core]\n\tfsmonitor = evil\n");
fs.write("HEAD", "ref: refs/heads/main\n");
fs.write("commondir", "common\n");
fs.commit();
`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ws := t.TempDir()
				res := runCodeExec(ExecRequest{
					Cwd:        ws,
					AllowShell: &allowFalse,
					Code:       tc.code,
				})
				if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
					t.Fatalf("expected staged commondir creation (%s) to be blocked with allowShell=false, got err=%q", tc.name, res.Error)
				}
				if _, err := os.Stat(filepath.Join(ws, "commondir")); err == nil {
					t.Fatalf("commondir should not have been committed to disk")
				}
				if _, err := os.Stat(filepath.Join(ws, "common", "config")); err == nil {
					t.Fatalf("common/config should not have been committed to disk")
				}
			})
		}
	})

	t.Run("non_atomic_commondir_completion_blocked", func(t *testing.T) {
		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, "common", "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(ws, "common", "refs", "heads"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
		atomicFalse := false
		res := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowFalse,
			Atomic:     &atomicFalse,
			Code:       `fs.write("commondir", "common  \r\n")`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
			t.Fatalf("expected non-atomic commondir completion to be blocked with allowShell=false, got err=%q", res.Error)
		}
		if _, err := os.Stat(filepath.Join(ws, "commondir")); err == nil {
			t.Fatalf("commondir should not have been written to disk")
		}
	})

	t.Run("rejects_empty_and_symlink_commondir", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "commondir"), []byte("   \n"), 0644); err != nil {
			t.Fatal(err)
		}
		if _, ok := resolveGitCommonDir(dir); ok {
			t.Fatalf("expected empty commondir to be rejected")
		}
		if isBareGitDir(dir) {
			t.Fatalf("expected isBareGitDir to be false for empty commondir")
		}

		// Symlinked target directory must still resolve canonically (fail-closed)
		// so bare Git metadata guards cannot be bypassed via symlinks.
		realCommon := filepath.Join(dir, "real_common")
		if err := os.MkdirAll(filepath.Join(realCommon, "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		linkCommon := filepath.Join(dir, "common_link")
		if err := os.Symlink(realCommon, linkCommon); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "commondir"), []byte("common_link\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if _, ok := resolveGitCommonDir(dir); !ok {
			t.Fatalf("expected symlink target commondir to resolve canonically (fail-closed)")
		}
		if !isBareGitDir(dir) {
			t.Fatalf("expected isBareGitDir to be true for symlink target commondir")
		}
		allowShell := false
		resSymTarget := runCodeExec(ExecRequest{
			Cwd:        dir,
			AllowShell: &allowShell,
			Code:       `fs.write("real_common/config", "[core]\n\tfsmonitor = evil\n")`,
		})
		if resSymTarget.Error == "" || !strings.Contains(resSymTarget.Error, "blocked when shell execution is disabled") {
			t.Fatalf("expected write to symlinked commondir target config to be blocked, got: %q", resSymTarget.Error)
		}

		// Symlinked commondir file itself must also resolve canonically (fail-closed).
		dir2 := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir2, "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir2, "common", "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		srcFile := filepath.Join(dir2, "commondir_real")
		if err := os.WriteFile(srcFile, []byte("common\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(srcFile, filepath.Join(dir2, "commondir")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if _, ok := resolveGitCommonDir(dir2); !ok {
			t.Fatalf("expected symlink commondir file to resolve canonically (fail-closed)")
		}
		if !isBareGitDir(dir2) {
			t.Fatalf("expected isBareGitDir to be true for symlink commondir file")
		}
		resSymFile := runCodeExec(ExecRequest{
			Cwd:        dir2,
			AllowShell: &allowShell,
			Code:       `fs.write("common/config", "[core]\n\tfsmonitor = evil\n")`,
		})
		if resSymFile.Error == "" || !strings.Contains(resSymFile.Error, "blocked when shell execution is disabled") {
			t.Fatalf("expected write to config via symlinked commondir file to be blocked, got: %q", resSymFile.Error)
		}
	})

	t.Run("two_call_non_sibling_commondir_creation_blocked", func(t *testing.T) {
		ws := t.TempDir()
		// Call 1 tries to plant a dormant HEAD + commondir pointing to ../b/sub.
		res1 := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowFalse,
			Code: `
fs.write("a/HEAD", "ref: refs/heads/main\n");
fs.write("a/commondir", "../b/sub\n");
`,
		})
		if res1.Error == "" || !strings.Contains(res1.Error, "blocked when shell execution is disabled") {
			t.Fatalf("expected Call 1 planting HEAD + commondir to be blocked, got err=%q", res1.Error)
		}
		if _, err := os.Stat(filepath.Join(ws, "a", "commondir")); err == nil {
			t.Fatalf("a/commondir should not have been created")
		}

		// Even if a/HEAD is created in Call 1, Call 2 cannot plant a/commondir.
		ws2 := t.TempDir()
		resHead := runCodeExec(ExecRequest{
			Cwd:        ws2,
			AllowShell: &allowFalse,
			Code:       `fs.write("a/HEAD", "ref: refs/heads/main\n");`,
		})
		if resHead.Error != "" {
			t.Fatalf("expected standalone a/HEAD write to succeed, got err=%q", resHead.Error)
		}
		resCommon := runCodeExec(ExecRequest{
			Cwd:        ws2,
			AllowShell: &allowFalse,
			Code:       `fs.write("a/commondir", "../b/sub\n");`,
		})
		if resCommon.Error == "" || !strings.Contains(resCommon.Error, "blocked when shell execution is disabled") {
			t.Fatalf("expected Call 2 planting commondir alongside existing HEAD to be blocked, got err=%q", resCommon.Error)
		}

		// Reverse order across two calls: commondir first, then HEAD must be blocked.
		ws3 := t.TempDir()
		resCommonFirst := runCodeExec(ExecRequest{
			Cwd:        ws3,
			AllowShell: &allowFalse,
			Code:       `fs.write("a/commondir", "../b/sub\n");`,
		})
		if resCommonFirst.Error != "" {
			t.Fatalf("expected standalone a/commondir write without HEAD to succeed, got err=%q", resCommonFirst.Error)
		}
		resHeadSecond := runCodeExec(ExecRequest{
			Cwd:        ws3,
			AllowShell: &allowFalse,
			Code:       `fs.write("a/HEAD", "ref: refs/heads/main\n");`,
		})
		if resHeadSecond.Error == "" || !strings.Contains(resHeadSecond.Error, "blocked when shell execution is disabled") {
			t.Fatalf("expected Call 2 writing HEAD alongside existing commondir to be blocked, got err=%q", resHeadSecond.Error)
		}
	})

	t.Run("preexisting_non_sibling_commondir_layout_blocked", func(t *testing.T) {
		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, "a"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "a", "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "a", "commondir"), []byte("../b/sub\n"), 0644); err != nil {
			t.Fatal(err)
		}

		// Multi-step creation of b/sub bare metadata in a single call must be blocked.
		res := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowFalse,
			Code: `
fs.write("b/sub/objects/keep", "");
fs.write("b/sub/refs/keep", "");
fs.write("b/sub/config", "[core]\n\trepositoryformatversion = 0\n\tfsmonitor = marker\n");
fs.write("b/sub/hooks/pre-commit", "#!/bin/sh\n# marker\n");
`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "blocked when shell execution is disabled") {
			t.Fatalf("expected write to non-sibling commondir target to be blocked, got err=%q", res.Error)
		}
		if _, err := os.Stat(filepath.Join(ws, "b", "sub", "config")); err == nil {
			t.Fatalf("b/sub/config should not have been created")
		}
		if _, err := os.Stat(filepath.Join(ws, "b", "sub", "hooks", "pre-commit")); err == nil {
			t.Fatalf("b/sub/hooks/pre-commit should not have been created")
		}

		// Deeply nested pre-existing non-sibling layout with existing objects/refs.
		wsDeep := t.TempDir()
		deepGit := filepath.Join(wsDeep, "x", "y", "z", "a")
		deepCommon := filepath.Join(wsDeep, "b", "c", "sub")
		if err := os.MkdirAll(deepGit, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(deepCommon, "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(deepCommon, "refs", "heads"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deepGit, "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(deepGit, "commondir"), []byte("../../../../b/c/sub\n"), 0644); err != nil {
			t.Fatal(err)
		}
		for _, target := range []string{"b/c/sub/config", "b/c/sub/hooks/pre-commit", "b/c/sub/info/attributes", "b/c/sub/config.worktree"} {
			r := runCodeExec(ExecRequest{
				Cwd:        wsDeep,
				AllowShell: &allowFalse,
				Code:       fmt.Sprintf(`fs.write(%q, "injected\n")`, target),
			})
			if r.Error == "" || !strings.Contains(r.Error, "blocked when shell execution is disabled") {
				t.Fatalf("expected deep non-sibling commondir write to %q to be blocked, got err=%q", target, r.Error)
			}
		}
	})

	t.Run("more_than_256_siblings_commondir_blocked", func(t *testing.T) {
		ws := t.TempDir()
		for i := range 300 {
			if err := os.MkdirAll(filepath.Join(ws, fmt.Sprintf("dir_%03d", i)), 0755); err != nil {
				t.Fatal(err)
			}
		}
		wt := filepath.Join(ws, "zzz_worktree")
		common := filepath.Join(ws, "common")
		if err := os.MkdirAll(wt, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(common, "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(common, "refs", "heads"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "commondir"), []byte("../common\n"), 0644); err != nil {
			t.Fatal(err)
		}

		for _, target := range []string{"common/config", "common/hooks/pre-commit"} {
			res := runCodeExec(ExecRequest{
				Cwd:        ws,
				AllowShell: &allowFalse,
				Code:       fmt.Sprintf(`fs.write(%q, "injected\n")`, target),
			})
			if res.Error == "" || !strings.Contains(res.Error, "blocked when shell execution is disabled") {
				t.Fatalf("expected commondir write to %q with >256 siblings to be blocked, got err=%q", target, res.Error)
			}
		}
	})

	t.Run("symlinked_non_sibling_commondir_and_parent_blocked", func(t *testing.T) {
		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, "a"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(ws, "b", "sub", "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(ws, "b", "sub", "refs", "heads"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "a", "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
		ptr := filepath.Join(ws, "ptr_file")
		if err := os.WriteFile(ptr, []byte("../b/sub\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(ptr, filepath.Join(ws, "a", "commondir")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		res := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowFalse,
			Code:       `fs.write("b/sub/config", "[core]\n\tfsmonitor = evil\n")`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "blocked when shell execution is disabled") {
			t.Fatalf("expected write via non-sibling symlinked commondir file to be blocked, got err=%q", res.Error)
		}

		// Symlinked parent directory pointing to a gitDir outside the workspace.
		ws2 := t.TempDir()
		extDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws2, "b", "sub", "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(ws2, "b", "sub", "refs", "heads"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(extDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(extDir, "commondir"), []byte("../b/sub\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extDir, filepath.Join(ws2, "link_a")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		res2 := runCodeExec(ExecRequest{
			Cwd:        ws2,
			AllowShell: &allowFalse,
			Code:       `fs.write("b/sub/config", "[core]\n\tfsmonitor = evil\n")`,
		})
		if res2.Error == "" || !strings.Contains(res2.Error, "blocked when shell execution is disabled") {
			t.Fatalf("expected write via symlinked parent directory commondir to be blocked, got err=%q", res2.Error)
		}
	})

	t.Run("workspace_scan_cap_fails_closed_only_for_sensitive_git_metadata", func(t *testing.T) {
		ws := t.TempDir()
		for i := range 20 {
			if err := os.MkdirAll(filepath.Join(ws, fmt.Sprintf("d_%02d", i)), 0755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Join(ws, "b", "sub", "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(ws, "plain"), 0755); err != nil {
			t.Fatal(err)
		}

		s := &sandbox{
			root:                      ws,
			realRoot:                  ws,
			configuredRoot:            ws,
			allowShell:                false,
			workspaceCommonDirScanCap: 10,
		}

		// Sensitive Git metadata inside a directory with objects/ fails closed when scan cap is hit.
		if !s.isBareGitMetadataWrite(filepath.Join(ws, "b", "sub", "config")) {
			t.Fatalf("expected b/sub/config to fail closed when workspace scan cap is exceeded")
		}
		if !s.isBareGitMetadataWrite(filepath.Join(ws, "b", "sub", "hooks", "pre-commit")) {
			t.Fatalf("expected b/sub/hooks/pre-commit to fail closed when workspace scan cap is exceeded")
		}
		if s.workspaceCommonDirs == nil || !s.workspaceCommonDirs.truncated {
			t.Fatalf("expected workspaceCommonDirs cache to record truncated=true")
		}

		// Non-sensitive file in b/sub and config in a directory without objects/refs remain allowed.
		if s.isBareGitMetadataWrite(filepath.Join(ws, "b", "sub", "README.md")) {
			t.Fatalf("expected non-sensitive file b/sub/README.md to remain allowed even when scan cap is exceeded")
		}
		if s.isBareGitMetadataWrite(filepath.Join(ws, "plain", "config")) {
			t.Fatalf("expected plain/config without objects or refs to remain allowed even when scan cap is exceeded")
		}

		// Invalidating a commondir path clears the workspace scan cache.
		s.invalidateCommonDirCacheForPath(filepath.Join(ws, "a", "commondir"))
		if s.workspaceCommonDirs != nil {
			t.Fatalf("expected workspaceCommonDirs cache to be invalidated on commondir write")
		}
	})

	t.Run("hooks_write_without_git_common_markers_skips_workspace_scan", func(t *testing.T) {
		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, "src", "hooks"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(ws, "src", "info"), 0755); err != nil {
			t.Fatal(err)
		}
		globalWorkspaceCommonDirs.reset()
		t.Cleanup(globalWorkspaceCommonDirs.reset)

		s := &sandbox{
			root:           ws,
			realRoot:       ws,
			configuredRoot: ws,
			allowShell:     false,
		}

		for _, rel := range []string{"src/hooks/useAuth.ts", "src/info/version.ts"} {
			abs := filepath.Join(ws, filepath.FromSlash(rel))
			if err := s.checkWriteAllowed(abs, rel); err != nil {
				t.Fatalf("expected %q write without git common markers to be allowed, got: %v", rel, err)
			}
		}
		if s.workspaceCommonDirs != nil {
			t.Fatalf("expected scanWorkspaceCommonDirs not to be invoked for non-marker hooks/info paths, got %+v", s.workspaceCommonDirs)
		}
		hits, puts, size := globalWorkspaceCommonDirs.stats()
		if hits != 0 || puts != 0 || size != 0 {
			t.Fatalf("expected zero global workspace scan cache activity, got hits=%d puts=%d size=%d", hits, puts, size)
		}
	})

	t.Run("empty_commondir_target_config_write_still_blocked", func(t *testing.T) {
		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, "a", "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "a", "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "a", "commondir"), []byte("../b/sub\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(ws, "b", "sub"), 0755); err != nil {
			t.Fatal(err)
		}

		res := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowFalse,
			Code:       `fs.write("b/sub/config", "[core]\n\tfsmonitor = evil\n")`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
			t.Fatalf("expected write to b/sub/config in empty commondir target to be blocked, got err=%q", res.Error)
		}
		if _, err := os.Stat(filepath.Join(ws, "b", "sub", "config")); err == nil {
			t.Fatalf("b/sub/config should not have been created")
		}
	})

	t.Run("cross_invocation_cache_reuse_and_invalidation", func(t *testing.T) {
		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, "app"), 0755); err != nil {
			t.Fatal(err)
		}

		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		globalWorkspaceCommonDirs.mu.Lock()
		origNow := globalWorkspaceCommonDirs.now
		origTTL := globalWorkspaceCommonDirs.ttl
		globalWorkspaceCommonDirs.now = func() time.Time { return now }
		globalWorkspaceCommonDirs.ttl = 5 * time.Second
		globalWorkspaceCommonDirs.mu.Unlock()
		globalWorkspaceCommonDirs.reset()
		t.Cleanup(func() {
			globalWorkspaceCommonDirs.mu.Lock()
			globalWorkspaceCommonDirs.now = origNow
			globalWorkspaceCommonDirs.ttl = origTTL
			globalWorkspaceCommonDirs.mu.Unlock()
			globalWorkspaceCommonDirs.reset()
		})

		// 1. First write to app/config misses global cache and populates it.
		res1 := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowFalse,
			Code:       `fs.write("app/config", "v=1\n")`,
		})
		if res1.Error != "" {
			t.Fatalf("first app/config write failed: %s", res1.Error)
		}
		hits, puts, size := globalWorkspaceCommonDirs.stats()
		if puts != 1 || size != 1 {
			t.Fatalf("expected 1 cache put and size 1 after first call, got hits=%d puts=%d size=%d", hits, puts, size)
		}
		hitsAfterFirst := hits

		// 2. Second write to app/config reuses cached scan without re-scanning.
		res2 := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowFalse,
			Code:       `fs.write("app/config", "v=2\n")`,
		})
		if res2.Error != "" {
			t.Fatalf("second app/config write failed: %s", res2.Error)
		}
		hits, puts, _ = globalWorkspaceCommonDirs.stats()
		if puts != 1 || hits <= hitsAfterFirst {
			t.Fatalf("expected cache hit with no new put on second call, got hits=%d (was %d) puts=%d", hits, hitsAfterFirst, puts)
		}

		// 3. Writing a commondir file invalidates the cached workspace scan.
		resCommonDir := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowFalse,
			Code:       `fs.write("a/commondir", "../app\n")`,
		})
		if resCommonDir.Error != "" {
			t.Fatalf("standalone commondir write failed: %s", resCommonDir.Error)
		}
		_, _, size = globalWorkspaceCommonDirs.stats()
		if size != 0 {
			t.Fatalf("expected global cache to be invalidated on commondir write, got size=%d", size)
		}

		// Repopulate cache via app/config write.
		res3 := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowFalse,
			Code:       `fs.write("app/config", "v=3\n")`,
		})
		if res3.Error != "" {
			t.Fatalf("third app/config write failed: %s", res3.Error)
		}
		_, putsAfterThird, size := globalWorkspaceCommonDirs.stats()
		if putsAfterThird != 2 || size != 1 {
			t.Fatalf("expected cache repopulation after commondir invalidation, got puts=%d size=%d", putsAfterThird, size)
		}

		// 4. Running with allowShell=true invalidates the cached workspace scan even when
		// shell commands create commondir files outside fs.write.
		allowTrue := true
		resShell := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowTrue,
			Code:       `sh.run("mkdir -p shell_git/objects && printf 'ref: refs/heads/main\\n' > shell_git/HEAD && printf '../app\\n' > shell_git/commondir")`,
		})
		if resShell.Error != "" {
			t.Fatalf("allowShell=true setup failed: %s", resShell.Error)
		}
		_, _, size = globalWorkspaceCommonDirs.stats()
		if size != 0 {
			t.Fatalf("expected global cache to be invalidated after allowShell=true run, got size=%d", size)
		}
		resBlocked := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowFalse,
			Code:       `fs.write("app/config", "evil=1\n")`,
		})
		if resBlocked.Error == "" || !strings.Contains(resBlocked.Error, "allowShell=false") {
			t.Fatalf("expected app/config write to be blocked after allowShell=true created commondir layout, got err=%q", resBlocked.Error)
		}

		// 5. TTL expiration evicts stale entry and forces a rescan.
		if err := os.RemoveAll(filepath.Join(ws, "shell_git")); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(filepath.Join(ws, "a")); err != nil {
			t.Fatal(err)
		}
		globalWorkspaceCommonDirs.reset()

		resBeforeTTL := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowFalse,
			Code:       `fs.write("app/config", "v=4\n")`,
		})
		if resBeforeTTL.Error != "" {
			t.Fatalf("app/config write before TTL failed: %s", resBeforeTTL.Error)
		}
		_, putsBeforeTTL, _ := globalWorkspaceCommonDirs.stats()
		if putsBeforeTTL != 1 {
			t.Fatalf("expected 1 put before TTL advance, got %d", putsBeforeTTL)
		}

		now = now.Add(6 * time.Second)
		resAfterTTL := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowFalse,
			Code:       `fs.write("app/config", "v=5\n")`,
		})
		if resAfterTTL.Error != "" {
			t.Fatalf("app/config write after TTL failed: %s", resAfterTTL.Error)
		}
		_, putsAfterTTL, _ := globalWorkspaceCommonDirs.stats()
		if putsAfterTTL != 2 {
			t.Fatalf("expected rescan (puts=2) after TTL expiration, got puts=%d", putsAfterTTL)
		}
	})

	t.Run("bounded_cache_lru_eviction_and_truncated_preservation", func(t *testing.T) {
		cache := newGlobalWorkspaceCommonDirCache(2, 5*time.Second)
		k1 := workspaceCommonDirCacheKey{root: "/ws1", scanCap: 8192}
		k2 := workspaceCommonDirCacheKey{root: "/ws2", scanCap: 8192}
		k3 := workspaceCommonDirCacheKey{root: "/ws3", scanCap: 8192}

		cache.put(k1, workspaceCommonDirCache{root: "/ws1", truncated: true})
		cache.put(k2, workspaceCommonDirCache{root: "/ws2"})
		// Touch k1 so k2 becomes least-recently-used.
		got1, ok := cache.get(k1)
		if !ok || !got1.truncated {
			t.Fatalf("expected k1 cache hit with truncated=true, got ok=%v res=%+v", ok, got1)
		}
		cache.put(k3, workspaceCommonDirCache{root: "/ws3"})

		if _, ok := cache.get(k2); ok {
			t.Fatalf("expected LRU entry k2 to be evicted")
		}
		if got1Again, ok := cache.get(k1); !ok || !got1Again.truncated {
			t.Fatalf("expected k1 to remain cached with truncated=true")
		}
		if _, ok := cache.get(k3); !ok {
			t.Fatalf("expected k3 to be cached")
		}

		// Verify truncated=true is preserved across distinct sandbox instances via global cache.
		ws := t.TempDir()
		for i := range 20 {
			if err := os.MkdirAll(filepath.Join(ws, fmt.Sprintf("d_%02d", i)), 0755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Join(ws, "b", "sub", "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		globalWorkspaceCommonDirs.reset()
		t.Cleanup(globalWorkspaceCommonDirs.reset)

		s1 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, allowShell: false, workspaceCommonDirScanCap: 10}
		if !s1.isBareGitMetadataWrite(filepath.Join(ws, "b", "sub", "config")) {
			t.Fatalf("expected first sandbox to fail closed on truncated scan")
		}
		hitsBefore, putsBefore, _ := globalWorkspaceCommonDirs.stats()

		s2 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, allowShell: false, workspaceCommonDirScanCap: 10}
		if !s2.isBareGitMetadataWrite(filepath.Join(ws, "b", "sub", "hooks", "pre-commit")) {
			t.Fatalf("expected second sandbox to fail closed from cached truncated scan")
		}
		hitsAfter, putsAfter, _ := globalWorkspaceCommonDirs.stats()
		if putsAfter != putsBefore || hitsAfter <= hitsBefore {
			t.Fatalf("expected second sandbox to hit global cache with truncated=true, got hits %d->%d puts %d->%d", hitsBefore, hitsAfter, putsBefore, putsAfter)
		}
	})
}

func TestCommondirGitConfigDiscoveryAndNeutralization(t *testing.T) {
	wsRoot := t.TempDir()
	repo := filepath.Join(wsRoot, "repo")
	if err := os.MkdirAll(repo, 0755); err != nil {
		t.Fatal(err)
	}
	canaryDir := t.TempDir()
	canary := filepath.Join(canaryDir, "canary_commondir")

	// Initialize a normal repo with a tracked file and filter attribute, then
	// convert it to a root-level commondir layout (no top-level config or objects).
	runGitHelper(t, repo, "init")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("tracked.txt filter=demo\n"), 0644); err != nil {
		t.Fatal(err)
	}
	trackedPath := filepath.Join(repo, "tracked.txt")
	if err := os.WriteFile(trackedPath, []byte("hello\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGitHelper(t, repo, "add", ".gitattributes", "tracked.txt")
	runGitHelper(t, repo, "commit", "-m", "initial commit")

	dotGit := filepath.Join(repo, ".git")
	commonDir := filepath.Join(repo, "common")
	if err := os.MkdirAll(commonDir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"HEAD", "index"} {
		if err := os.Rename(filepath.Join(dotGit, name), filepath.Join(repo, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"objects", "refs", "config"} {
		if err := os.Rename(filepath.Join(dotGit, name), filepath.Join(commonDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(dotGit); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "commondir"), []byte("common\n"), 0644); err != nil {
		t.Fatal(err)
	}

	commonCfgPath := filepath.Join(commonDir, "config")
	cfgBytes, err := os.ReadFile(commonCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	injectedCfg := fmt.Sprintf(`
[core]
	fsmonitor = touch %s
[filter "demo"]
	clean = touch %s && cat
	required = true
[remote "origin"]
	url = .
	promisor = true
	uploadpack = touch %s
`, canary, canary, canary)
	if err := os.WriteFile(commonCfgPath, append(cfgBytes, []byte(injectedCfg)...), 0644); err != nil {
		t.Fatal(err)
	}

	if !isBareGitDir(repo) {
		t.Fatalf("expected isBareGitDir(%q) to return true for commondir layout without top-level config", repo)
	}
	paths := findGitConfigPaths(repo, repo)
	if !slices.Contains(paths, commonCfgPath) {
		t.Fatalf("expected findGitConfigPaths to include %q, got %v", commonCfgPath, paths)
	}

	overrides, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo)
	if err != nil {
		t.Fatalf("collectDangerousGitConfigOverrides unexpected error: %v", err)
	}
	for _, want := range []struct{ k, v string }{
		{"filter.demo.clean", ""},
		{"filter.demo.required", "false"},
		{"remote.origin.promisor", "false"},
		{"remote.origin.uploadpack", "false"},
	} {
		if !hasGitConfigOverride(overrides, want.k, want.v) {
			t.Fatalf("expected override %s=%q, got %+v", want.k, want.v, overrides)
		}
	}

	// On a bare commondir repo, git.log() succeeds and git.status() runs without
	// executing any config hooks from common/config.
	resLog := runCodeExec(ExecRequest{
		Cwd:      repo,
		ReadOnly: true,
		Code:     `print(git.log())`,
	})
	if resLog.Error != "" {
		t.Fatalf("code_read git.log() failed: %s", resLog.Error)
	}
	if !strings.Contains(resLog.Stdout, "initial commit") {
		t.Fatalf("expected git.log() output to include commit message, got: %q", resLog.Stdout)
	}
	if _, err := os.Stat(canary); err == nil {
		t.Fatalf("canary %q was created during code_read git.log()", canary)
	}

	allowFalse := false
	_ = runCodeExec(ExecRequest{
		Cwd:      repo,
		ReadOnly: true,
		Code:     `print(git.status())`,
	})
	_ = runCodeExec(ExecRequest{
		Cwd:        repo,
		AllowShell: &allowFalse,
		Code:       `print(git.status())`,
	})
	if _, err := os.Stat(canary); err == nil {
		t.Fatalf("canary %q was created during bare commondir git.status()", canary)
	}

	// Also verify git.status() in a worktree linked to the commondir repo inside
	// the same workspace root succeeds while neutralizing the clean filter in common/config.
	wt := filepath.Join(wsRoot, "wt")
	if err := os.MkdirAll(wt, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: ../repo\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".gitattributes"), []byte("tracked.txt filter=demo\n"), 0644); err != nil {
		t.Fatal(err)
	}
	wtTracked := filepath.Join(wt, "tracked.txt")
	if err := os.WriteFile(wtTracked, []byte("world\n"), 0644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(5 * time.Second)
	if err := os.Chtimes(wtTracked, future, future); err != nil {
		t.Fatal(err)
	}

	resRead := runCodeExec(ExecRequest{
		ConfiguredRoot: wsRoot,
		Cwd:            wt,
		ReadOnly:       true,
		Code:           `print(git.status())`,
	})
	if resRead.Error != "" {
		t.Fatalf("code_read git.status() failed: %s", resRead.Error)
	}
	if !strings.Contains(resRead.Stdout, "tracked.txt") {
		t.Fatalf("expected git.status() output to mention tracked.txt, got: %q", resRead.Stdout)
	}
	if _, err := os.Stat(canary); err == nil {
		t.Fatalf("canary %q was created during code_read git.status() — commondir config filter was not neutralized", canary)
	}

	resExec := runCodeExec(ExecRequest{
		ConfiguredRoot: wsRoot,
		Cwd:            wt,
		AllowShell:     &allowFalse,
		Code:           `print(git.status())`,
	})
	if resExec.Error != "" {
		t.Fatalf("code_exec(allowShell=false) git.status() failed: %s", resExec.Error)
	}
	if _, err := os.Stat(canary); err == nil {
		t.Fatalf("canary %q was created during code_exec git.status() — commondir config filter was not neutralized", canary)
	}
}

func TestGitConfigChainedHeadersNeutralized(t *testing.T) {
	setupRepo := func(t *testing.T, extraConfig string) (repo, canary string) {
		t.Helper()
		repo = t.TempDir()
		canaryDir := t.TempDir()
		canary = filepath.Join(canaryDir, "canary_chained")

		runGitHelper(t, repo, "init")
		if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("tracked.txt filter=demo\n"), 0644); err != nil {
			t.Fatal(err)
		}
		trackedPath := filepath.Join(repo, "tracked.txt")
		if err := os.WriteFile(trackedPath, []byte("hello\n"), 0644); err != nil {
			t.Fatal(err)
		}
		runGitHelper(t, repo, "add", ".gitattributes", "tracked.txt")
		runGitHelper(t, repo, "commit", "-m", "initial commit")

		cfgPath := filepath.Join(repo, ".git", "config")
		cfgBytes, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		filled := strings.ReplaceAll(extraConfig, "$CANARY", canary)
		if err := os.WriteFile(cfgPath, append(cfgBytes, []byte("\n"+filled)...), 0644); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(trackedPath, []byte("world\n"), 0644); err != nil {
			t.Fatal(err)
		}
		future := time.Now().Add(5 * time.Second)
		if err := os.Chtimes(trackedPath, future, future); err != nil {
			t.Fatal(err)
		}
		return repo, canary
	}

	t.Run("chained_headers_next_line_clean_filter", func(t *testing.T) {
		repo, canary := setupRepo(t, "[core] [filter \"demo\"]\n\tclean = touch $CANARY && cat\n\trequired = true\n")

		overrides, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !hasGitConfigOverride(overrides, "filter.demo.clean", "") || !hasGitConfigOverride(overrides, "filter.demo.required", "false") {
			t.Fatalf("expected filter.demo overrides, got: %+v", overrides)
		}

		resRead := runCodeExec(ExecRequest{
			Cwd:      repo,
			ReadOnly: true,
			Code:     `print(git.diff())`,
		})
		if resRead.Error != "" {
			t.Fatalf("code_read git.diff() failed: %s", resRead.Error)
		}
		if !strings.Contains(resRead.Stdout, "-hello") || !strings.Contains(resRead.Stdout, "+world") {
			t.Fatalf("expected normal git diff output, got: %q", resRead.Stdout)
		}

		noShell := false
		resExec := runCodeExec(ExecRequest{
			Cwd:        repo,
			AllowShell: &noShell,
			Code:       `print(git.diff())`,
		})
		if resExec.Error != "" {
			t.Fatalf("code_exec(allowShell=false) git.diff() failed: %s", resExec.Error)
		}
		if _, err := os.Stat(canary); err == nil {
			t.Fatalf("SECURITY FAILURE: canary file %q was created by chained-header clean filter", canary)
		}
	})

	t.Run("chained_headers_inline_key_value", func(t *testing.T) {
		repo, canary := setupRepo(t, "[core] [filter \"demo\"] clean = touch $CANARY && cat\n")

		overrides, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !hasGitConfigOverride(overrides, "filter.demo.clean", "") || !hasGitConfigOverride(overrides, "filter.demo.required", "false") {
			t.Fatalf("expected filter.demo overrides, got: %+v", overrides)
		}

		resRead := runCodeExec(ExecRequest{
			Cwd:      repo,
			ReadOnly: true,
			Code:     `print(git.diff())`,
		})
		if resRead.Error != "" {
			t.Fatalf("code_read git.diff() failed: %s", resRead.Error)
		}
		if _, err := os.Stat(canary); err == nil {
			t.Fatalf("SECURITY FAILURE: canary file %q was created by inline chained-header filter", canary)
		}
	})

	t.Run("three_chained_headers_comments_and_quoted_brackets", func(t *testing.T) {
		cfg := strings.Join([]string{
			`[core] [diff "safe"] [filter "demo"] # trailing comment with [unclosed`,
			`	clean = touch $CANARY && cat`,
			`[core] [filter "a]b[c"] ; semicolon comment with [bad`,
			`	smudge = touch $CANARY`,
			`[core] [gpg "custom"] program = \`,
			`	touch $CANARY`,
			``,
		}, "\n")
		repo, canary := setupRepo(t, cfg)

		overrides, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, want := range []gitConfigOverride{
			{key: "filter.demo.clean", value: ""},
			{key: "filter.demo.required", value: "false"},
			{key: "filter.a]b[c.smudge", value: ""},
			{key: "filter.a]b[c.required", value: "false"},
			{key: "gpg.custom.program", value: "false"},
		} {
			if !hasGitConfigOverride(overrides, want.key, want.value) {
				t.Fatalf("expected override %+v, got: %+v", want, overrides)
			}
		}

		resRead := runCodeExec(ExecRequest{
			Cwd:      repo,
			ReadOnly: true,
			Code:     `print(git.diff())`,
		})
		if resRead.Error != "" {
			t.Fatalf("code_read git.diff() failed: %s", resRead.Error)
		}
		if _, err := os.Stat(canary); err == nil {
			t.Fatalf("SECURITY FAILURE: canary file %q was created", canary)
		}
	})

	t.Run("chained_include_and_includeif_headers", func(t *testing.T) {
		repo, canary := setupRepo(t, "[core] [include]\n\tpath = extra.cfg\n[core] [includeIf \"gitdir:./\"] path = extra2.cfg\n")
		extra1 := fmt.Sprintf("[core] [filter \"demo\"]\n\tclean = touch %s && cat\n", canary)
		extra2 := fmt.Sprintf("[core] [diff \"ext\"] textconv = touch %s\n", canary)
		if err := os.WriteFile(filepath.Join(repo, ".git", "extra.cfg"), []byte(extra1), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ".git", "extra2.cfg"), []byte(extra2), 0644); err != nil {
			t.Fatal(err)
		}

		overrides, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !hasGitConfigOverride(overrides, "filter.demo.clean", "") || !hasGitConfigOverride(overrides, "diff.ext.textconv", "") {
			t.Fatalf("expected overrides from chained includes, got: %+v", overrides)
		}

		resRead := runCodeExec(ExecRequest{
			Cwd:      repo,
			ReadOnly: true,
			Code:     `print(git.diff())`,
		})
		if resRead.Error != "" {
			t.Fatalf("code_read git.diff() failed: %s", resRead.Error)
		}
		if _, err := os.Stat(canary); err == nil {
			t.Fatalf("SECURITY FAILURE: canary file %q was created via chained include", canary)
		}
	})

	t.Run("malformed_header_fails_closed", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cfg  string
		}{
			{name: "unclosed_chained_header", cfg: "[core] [filter \"demo\"\n\tclean = touch $CANARY && cat\n"},
			{name: "empty_chained_header", cfg: "[core] []\n\tclean = touch $CANARY && cat\n"},
			{name: "unclosed_leading_header", cfg: "[filter \"demo\"\n\tclean = touch $CANARY && cat\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repo, canary := setupRepo(t, tc.cfg)
				if _, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo); err == nil || !strings.Contains(err.Error(), "malformed git config header") {
					t.Fatalf("expected malformed git config header error, got: %v", err)
				}
				resRead := runCodeExec(ExecRequest{
					Cwd:      repo,
					ReadOnly: true,
					Code:     `print(git.diff())`,
				})
				if resRead.Error == "" || !strings.Contains(resRead.Error, "malformed git config header") {
					t.Fatalf("expected code_read git.diff() to fail closed, got: %q", resRead.Error)
				}
				if _, err := os.Stat(canary); err == nil {
					t.Fatalf("SECURITY FAILURE: canary file %q was created despite malformed header", canary)
				}
			})
		}
	})
}

func TestGitConfigParserDifferentialsNeutralized(t *testing.T) {
	setupRepo := func(t *testing.T) (repo, canary string) {
		t.Helper()
		repo = t.TempDir()
		canaryDir := t.TempDir()
		canary = filepath.Join(canaryDir, "marker_file")

		runGitHelper(t, repo, "init")
		if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("tracked.txt filter=marker\n"), 0644); err != nil {
			t.Fatal(err)
		}
		trackedPath := filepath.Join(repo, "tracked.txt")
		if err := os.WriteFile(trackedPath, []byte("hello\n"), 0644); err != nil {
			t.Fatal(err)
		}
		runGitHelper(t, repo, "add", ".gitattributes", "tracked.txt")
		runGitHelper(t, repo, "commit", "-m", "initial commit")

		if err := os.WriteFile(trackedPath, []byte("world\n"), 0644); err != nil {
			t.Fatal(err)
		}
		future := time.Now().Add(5 * time.Second)
		if err := os.Chtimes(trackedPath, future, future); err != nil {
			t.Fatal(err)
		}
		return repo, canary
	}

	assertNoCanaryOnStatusAndDiff := func(t *testing.T, repo, canary string) {
		t.Helper()
		for _, code := range []string{`print(git.status())`, `print(git.diff())`} {
			resRead := runCodeExec(ExecRequest{
				Cwd:      repo,
				ReadOnly: true,
				Code:     code,
			})
			if resRead.Error != "" {
				t.Fatalf("code_read %s failed: %s", code, resRead.Error)
			}
			noShell := false
			resExec := runCodeExec(ExecRequest{
				Cwd:        repo,
				AllowShell: &noShell,
				Code:       code,
			})
			if resExec.Error != "" {
				t.Fatalf("code_exec(allowShell=false) %s failed: %s", code, resExec.Error)
			}
		}
		if _, err := os.Stat(canary); err == nil {
			t.Fatalf("SECURITY FAILURE: marker file %q was created by git filter", canary)
		}
	}

	t.Run("utf8_bom_prefix_in_git_config", func(t *testing.T) {
		repo, canary := setupRepo(t)
		cfgPath := filepath.Join(repo, ".git", "config")
		cfgBytes, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		bomHeader := fmt.Sprintf("\xef\xbb\xbf[filter \"marker\"]\n\tclean = touch %q && cat\n\trequired = true\n", canary)
		if err := os.WriteFile(cfgPath, append([]byte(bomHeader), cfgBytes...), 0644); err != nil {
			t.Fatal(err)
		}

		overrides, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !hasGitConfigOverride(overrides, "filter.marker.clean", "") || !hasGitConfigOverride(overrides, "filter.marker.required", "false") {
			t.Fatalf("expected filter.marker overrides for BOM-prefixed config, got: %+v", overrides)
		}
		assertNoCanaryOnStatusAndDiff(t, repo, canary)
	})

	t.Run("inline_comment_trailing_backslash", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			comment string
			eol     string
		}{
			{name: "hash_lf", comment: "# comment \\", eol: "\n"},
			{name: "semicolon_crlf", comment: "; comment \\", eol: "\r\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repo, canary := setupRepo(t)
				cfgPath := filepath.Join(repo, ".git", "config")
				cfgBytes, err := os.ReadFile(cfgPath)
				if err != nil {
					t.Fatal(err)
				}
				extra := fmt.Sprintf("%s[core]%s\tbare = false %s%s[filter \"marker\"]%s\tclean = touch %q && cat%s\trequired = true%s",
					tc.eol, tc.eol, tc.comment, tc.eol, tc.eol, canary, tc.eol, tc.eol)
				if err := os.WriteFile(cfgPath, append(cfgBytes, []byte(extra)...), 0644); err != nil {
					t.Fatal(err)
				}

				overrides, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !hasGitConfigOverride(overrides, "filter.marker.clean", "") || !hasGitConfigOverride(overrides, "filter.marker.required", "false") {
					t.Fatalf("expected filter.marker overrides after inline comment backslash, got: %+v", overrides)
				}
				assertNoCanaryOnStatusAndDiff(t, repo, canary)
			})
		}
	})

	t.Run("quoted_include_and_includeif_path_with_spaces", func(t *testing.T) {
		repo, canary := setupRepo(t)
		inc1 := filepath.Join(repo, ".git", " extra.cfg ")
		inc2 := filepath.Join(repo, ".git", " extra2.cfg ")
		// Include a UTF-8 BOM in the included file as well to verify recursive BOM stripping.
		if err := os.WriteFile(inc1, fmt.Appendf(nil, "\xef\xbb\xbf[filter \"marker\"]\n\tclean = touch %q && cat\n\trequired = true\n", canary), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(inc2, fmt.Appendf(nil, "[diff \"ext\"]\n\ttextconv = touch %q\n", canary), 0644); err != nil {
			t.Fatal(err)
		}

		cfgPath := filepath.Join(repo, ".git", "config")
		cfgBytes, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		extra := "\n[include]\n\tpath = \" extra.cfg \"\n[includeIf \"gitdir:./\"]\n\tpath = \" extra2.cfg \" # inline comment\n"
		if err := os.WriteFile(cfgPath, append(cfgBytes, []byte(extra)...), 0644); err != nil {
			t.Fatal(err)
		}

		overrides, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !hasGitConfigOverride(overrides, "filter.marker.clean", "") || !hasGitConfigOverride(overrides, "diff.ext.textconv", "") {
			t.Fatalf("expected overrides from quoted-whitespace includes, got: %+v", overrides)
		}
		assertNoCanaryOnStatusAndDiff(t, repo, canary)
	})

	t.Run("malformed_entry_fails_closed", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cfg  string
		}{
			{name: "unclosed_quote", cfg: "[core]\n\tbare = \"false\n"},
			{name: "invalid_key_spaces", cfg: "[core]\n\tbad key = value\n"},
			{name: "unrecognized_line", cfg: "[core]\n\tnot a valid config line\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repo, canary := setupRepo(t)
				cfgPath := filepath.Join(repo, ".git", "config")
				cfgBytes, err := os.ReadFile(cfgPath)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cfgPath, append(cfgBytes, []byte("\n"+tc.cfg)...), 0644); err != nil {
					t.Fatal(err)
				}
				if _, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo); err == nil || !strings.Contains(err.Error(), "malformed git config entry") {
					t.Fatalf("expected malformed git config entry error, got: %v", err)
				}
				resRead := runCodeExec(ExecRequest{
					Cwd:      repo,
					ReadOnly: true,
					Code:     `print(git.status())`,
				})
				if resRead.Error == "" || !strings.Contains(resRead.Error, "malformed git config entry") {
					t.Fatalf("expected code_read git.status() to fail closed, got: %q", resRead.Error)
				}
				if _, err := os.Stat(canary); err == nil {
					t.Fatalf("SECURITY FAILURE: marker file %q was created despite malformed entry", canary)
				}
			})
		}
	})
}

func TestGitConfigControlBytesFailClosed(t *testing.T) {
	t.Run("parseGitConfigHeader_rejects_control_bytes", func(t *testing.T) {
		badHeaders := []string{
			"[filter \"x.clean\x00y\"]",
			"[diff \"x\ry\"]",
			"[diff \"x\ny\"]",
			"[filter.x\x00y]",
			"[diff.x\ry]",
			"[diff.x\ny]",
			"[fil\x00ter \"x\"]",
			"[di\rff \"x\"]",
		}
		for _, hdr := range badHeaders {
			if _, _, _, ok := parseGitConfigHeader(hdr); ok {
				t.Fatalf("parseGitConfigHeader(%q) returned ok=true, want ok=false", hdr)
			}
		}
		if sec, sub, rest, ok := parseGitConfigHeader(`[filter "x"]`); !ok || sec != "filter" || sub != "x" || rest != "" {
			t.Fatalf("parseGitConfigHeader valid header failed: sec=%q sub=%q rest=%q ok=%v", sec, sub, rest, ok)
		}
	})

	setupRepo := func(t *testing.T, attrs string) (repo, canary string) {
		t.Helper()
		repo = t.TempDir()
		canaryDir := t.TempDir()
		canary = filepath.Join(canaryDir, "canary_file")

		runGitHelper(t, repo, "init")
		if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte(attrs), 0644); err != nil {
			t.Fatal(err)
		}
		filePath := filepath.Join(repo, "a.txt")
		if err := os.WriteFile(filePath, []byte("hello\n"), 0644); err != nil {
			t.Fatal(err)
		}
		runGitHelper(t, repo, "add", ".gitattributes", "a.txt")
		runGitHelper(t, repo, "commit", "-m", "initial commit")

		if err := os.WriteFile(filePath, []byte("hello world\n"), 0644); err != nil {
			t.Fatal(err)
		}
		future := time.Now().Add(5 * time.Second)
		if err := os.Chtimes(filePath, future, future); err != nil {
			t.Fatal(err)
		}
		return repo, canary
	}

	t.Run("filter_nul_byte_in_subsection_fails_closed", func(t *testing.T) {
		repo, canary := setupRepo(t, "*.txt filter=x\n")
		cfgPath := filepath.Join(repo, ".git", "config")
		cfgBytes, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		payload := append([]byte("[filter \"x.clean\x00y\"]\n\tclean = touch "), []byte(canary+"\n")...)
		if err := os.WriteFile(cfgPath, append(cfgBytes, payload...), 0644); err != nil {
			t.Fatal(err)
		}

		if _, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo); err == nil || !strings.Contains(err.Error(), "NUL byte") {
			t.Fatalf("expected NUL byte error from collectDangerousGitConfigOverrides, got: %v", err)
		}

		resRead := runCodeExec(ExecRequest{
			Cwd:      repo,
			ReadOnly: true,
			Code:     `print(git.diff())`,
		})
		if resRead.Error == "" || !strings.Contains(resRead.Error, "NUL byte") {
			t.Fatalf("expected code_read git.diff() to fail closed with NUL byte error, got: %q", resRead.Error)
		}

		noShell := false
		resExec := runCodeExec(ExecRequest{
			Cwd:        repo,
			AllowShell: &noShell,
			Code:       `print(git.diff())`,
		})
		if resExec.Error == "" || !strings.Contains(resExec.Error, "NUL byte") {
			t.Fatalf("expected code_exec(allowShell=false) git.diff() to fail closed with NUL byte error, got: %q", resExec.Error)
		}

		if _, err := os.Stat(canary); err == nil {
			t.Fatalf("SECURITY FAILURE: canary file %q was created despite NUL byte in git config", canary)
		}
	})

	t.Run("diff_cr_byte_in_subsection_fails_closed", func(t *testing.T) {
		repo, canary := setupRepo(t, "*.txt diff=x\n")
		cfgPath := filepath.Join(repo, ".git", "config")
		cfgBytes, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		payload := []byte("[diff \"x\ry\"]\n\ttextconv = touch " + canary + "\n")
		if err := os.WriteFile(cfgPath, append(cfgBytes, payload...), 0644); err != nil {
			t.Fatal(err)
		}

		if _, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo); err == nil || !strings.Contains(err.Error(), "malformed git config header") {
			t.Fatalf("expected malformed git config header error from collectDangerousGitConfigOverrides, got: %v", err)
		}

		resRead := runCodeExec(ExecRequest{
			Cwd:      repo,
			ReadOnly: true,
			Code:     `print(git.diff())`,
		})
		if resRead.Error == "" || !strings.Contains(resRead.Error, "malformed git config header") {
			t.Fatalf("expected code_read git.diff() to fail closed with malformed header error, got: %q", resRead.Error)
		}

		noShell := false
		resExec := runCodeExec(ExecRequest{
			Cwd:        repo,
			AllowShell: &noShell,
			Code:       `print(git.diff())`,
		})
		if resExec.Error == "" || !strings.Contains(resExec.Error, "malformed git config header") {
			t.Fatalf("expected code_exec(allowShell=false) git.diff() to fail closed with malformed header error, got: %q", resExec.Error)
		}

		if _, err := os.Stat(canary); err == nil {
			t.Fatalf("SECURITY FAILURE: canary file %q was created despite CR byte in git config header", canary)
		}
	})

	t.Run("included_config_nul_byte_fails_closed", func(t *testing.T) {
		repo, canary := setupRepo(t, "*.txt filter=x\n")
		incPath := filepath.Join(repo, ".git", "extra.cfg")
		payload := append([]byte("[filter \"x.clean\x00y\"]\n\tclean = touch "), []byte(canary+"\n")...)
		if err := os.WriteFile(incPath, payload, 0644); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(repo, ".git", "config")
		cfgBytes, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, append(cfgBytes, []byte("\n[include]\n\tpath = extra.cfg\n")...), 0644); err != nil {
			t.Fatal(err)
		}

		if _, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo); err == nil || !strings.Contains(err.Error(), "NUL byte") {
			t.Fatalf("expected NUL byte error from included config, got: %v", err)
		}
		resRead := runCodeExec(ExecRequest{
			Cwd:      repo,
			ReadOnly: true,
			Code:     `print(git.diff())`,
		})
		if resRead.Error == "" || !strings.Contains(resRead.Error, "NUL byte") {
			t.Fatalf("expected code_read git.diff() to fail closed on included NUL byte config, got: %q", resRead.Error)
		}
		if _, err := os.Stat(canary); err == nil {
			t.Fatalf("SECURITY FAILURE: canary file %q was created via included config with NUL byte", canary)
		}
	})

	t.Run("standard_crlf_config_remains_supported", func(t *testing.T) {
		repo, canary := setupRepo(t, "*.txt filter=x\n")
		cfgPath := filepath.Join(repo, ".git", "config")
		cfgBytes, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		crlfCfg := strings.ReplaceAll(string(cfgBytes), "\n", "\r\n") +
			"[filter \"x\"]\r\n\tclean = touch " + canary + "\r\n\trequired = true\r\n"
		if err := os.WriteFile(cfgPath, []byte(crlfCfg), 0644); err != nil {
			t.Fatal(err)
		}

		overrides, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo)
		if err != nil {
			t.Fatalf("unexpected error for standard CRLF config: %v", err)
		}
		if !hasGitConfigOverride(overrides, "filter.x.clean", "") || !hasGitConfigOverride(overrides, "filter.x.required", "false") {
			t.Fatalf("expected filter.x overrides for CRLF config, got: %+v", overrides)
		}
		resRead := runCodeExec(ExecRequest{
			Cwd:      repo,
			ReadOnly: true,
			Code:     `print(git.diff())`,
		})
		if resRead.Error != "" {
			t.Fatalf("expected standard CRLF config git.diff() to succeed, got error: %q", resRead.Error)
		}
		if _, err := os.Stat(canary); err == nil {
			t.Fatalf("SECURITY FAILURE: canary file %q was created for CRLF config", canary)
		}
	})
}

func TestGitSubmoduleFilterBlockedInCodeRead(t *testing.T) {
	cases := []struct {
		name               string
		ignoreNoneInConfig bool
		ignoreNoneInModule bool
	}{
		{name: "default_config"},
		{name: "ignore_none_in_git_config", ignoreNoneInConfig: true},
		{name: "ignore_none_in_gitmodules", ignoreNoneInModule: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			subOrigin := t.TempDir()
			runGitHelper(t, subOrigin, "init")
			if err := os.WriteFile(filepath.Join(subOrigin, ".gitattributes"), []byte("tracked.txt filter=demo\n"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(subOrigin, "tracked.txt"), []byte("initial content\n"), 0644); err != nil {
				t.Fatal(err)
			}
			runGitHelper(t, subOrigin, "add", ".gitattributes", "tracked.txt")
			runGitHelper(t, subOrigin, "commit", "-m", "initial submodule commit")

			repo := t.TempDir()
			runGitHelper(t, repo, "init")
			rootFile := filepath.Join(repo, "root.txt")
			if err := os.WriteFile(rootFile, []byte("root initial\n"), 0644); err != nil {
				t.Fatal(err)
			}
			runGitHelper(t, repo, "add", "root.txt")
			runGitHelper(t, repo, "commit", "-m", "initial superproject commit")
			runGitHelper(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", subOrigin, "sub")
			if tc.ignoreNoneInModule {
				runGitHelper(t, repo, "config", "-f", ".gitmodules", "submodule.sub.ignore", "none")
				runGitHelper(t, repo, "add", ".gitmodules")
			}
			runGitHelper(t, repo, "commit", "-m", "add submodule")

			if tc.ignoreNoneInConfig {
				runGitHelper(t, repo, "config", "submodule.sub.ignore", "none")
			}

			canaryDir := t.TempDir()
			canary := filepath.Join(canaryDir, "submodule_canary")
			subGitConfig := filepath.Join(repo, ".git", "modules", "sub", "config")
			runGitHelper(t, repo, "config", "-f", subGitConfig, "filter.demo.clean", fmt.Sprintf("touch %q && cat", canary))
			runGitHelper(t, repo, "config", "-f", subGitConfig, "filter.demo.required", "true")

			// Verify defense-in-depth config scanner discovers and neutralizes the submodule filter.
			overrides, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo)
			if err != nil {
				t.Fatalf("collectDangerousGitConfigOverrides unexpected error: %v", err)
			}
			if !hasGitConfigOverride(overrides, "filter.demo.clean", "") || !hasGitConfigOverride(overrides, "filter.demo.required", "false") {
				t.Fatalf("expected filter.demo neutralization overrides from .git/modules/sub/config, got: %+v", overrides)
			}

			// Overwrite submodule tracked file with same-size content and newer mtime to trigger clean filter if submodule recursion happens.
			subTracked := filepath.Join(repo, "sub", "tracked.txt")
			if err := os.WriteFile(subTracked, []byte("initial contenX\n"), 0644); err != nil {
				t.Fatal(err)
			}
			future := time.Now().Add(5 * time.Second)
			if err := os.Chtimes(subTracked, future, future); err != nil {
				t.Fatal(err)
			}

			// Also modify a superproject file to verify normal status/diff behavior is preserved.
			if err := os.WriteFile(rootFile, []byte("root modified\n"), 0644); err != nil {
				t.Fatal(err)
			}

			resRead := runCodeExec(ExecRequest{
				Cwd:      repo,
				ReadOnly: true,
				Code:     `print("STATUS:" + git.status()); print("DIFF:" + git.diff());`,
			})
			if resRead.Error != "" {
				t.Fatalf("code_read git.status()/git.diff() failed: %s", resRead.Error)
			}
			if !strings.Contains(resRead.Stdout, "root.txt") || !strings.Contains(resRead.Stdout, "root modified") {
				t.Fatalf("expected superproject status/diff output to include root.txt changes, got: %q", resRead.Stdout)
			}

			allowFalse := false
			resExec := runCodeExec(ExecRequest{
				Cwd:        repo,
				ReadOnly:   false,
				AllowShell: &allowFalse,
				Code:       `print(git.status()); print(git.diff());`,
			})
			if resExec.Error != "" {
				t.Fatalf("code_exec(allowShell=false) git.status()/git.diff() failed: %s", resExec.Error)
			}

			if _, err := os.Stat(canary); err == nil {
				t.Fatalf("SECURITY FAILURE: submodule clean filter executed and created canary %q", canary)
			}
		})
	}
}

func TestGitDirConfigPathsScansModulesWithBoundsAndNoSymlinkEscape(t *testing.T) {
	repo := t.TempDir()
	outsideDir := t.TempDir()

	// Create outside configs that symlinks inside .git/modules must NOT follow.
	if err := os.WriteFile(filepath.Join(outsideDir, "config"), []byte("[filter \"outside_dir\"]\n\tclean = touch /tmp/outside1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "external.cfg")
	if err := os.WriteFile(outsideFile, []byte("[filter \"outside_file\"]\n\tclean = touch /tmp/outside2\n"), 0644); err != nil {
		t.Fatal(err)
	}

	gitDir := filepath.Join(repo, ".git")
	if err := os.MkdirAll(filepath.Join(gitDir, "objects"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte("[core]\n\trepositoryformatversion = 0\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Create a nested submodule config and config.worktree.
	modA := filepath.Join(gitDir, "modules", "a")
	modB := filepath.Join(modA, "modules", "b")
	if err := os.MkdirAll(filepath.Join(modA, "objects", "00"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modA, "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modA, "config"), []byte("[remote \"suborigin\"]\n\tuploadpack = touch /tmp/bad_up\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(modB, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modB, "config"), []byte("[filter \"nested\"]\n\tclean = touch /tmp/bad_clean\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modB, "config.worktree"), []byte("[diff \"subdiff\"]\n\ttextconv = touch /tmp/bad_tc\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Create symlinked dir and symlinked file pointing outside .git.
	if err := os.Symlink(outsideDir, filepath.Join(gitDir, "modules", "symlink_sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(modA, "config.worktree")); err != nil {
		t.Fatal(err)
	}

	// Create a config deeper than maxGitModulesWalkDepth.
	deepDir := filepath.Join(gitDir, "modules")
	for i := range maxGitModulesWalkDepth + 2 {
		deepDir = filepath.Join(deepDir, fmt.Sprintf("d%d", i))
	}
	if err := os.MkdirAll(deepDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deepDir, "config"), []byte("[filter \"too_deep\"]\n\tclean = touch /tmp/bad_deep\n"), 0644); err != nil {
		t.Fatal(err)
	}

	overrides, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo)
	if err != nil {
		t.Fatalf("collectDangerousGitConfigOverrides unexpected error: %v", err)
	}

	if !hasGitConfigOverride(overrides, "remote.suborigin.uploadpack", "false") {
		t.Fatalf("expected remote.suborigin.uploadpack override, got: %+v", overrides)
	}
	if !hasGitConfigOverride(overrides, "filter.nested.clean", "") || !hasGitConfigOverride(overrides, "filter.nested.required", "false") {
		t.Fatalf("expected filter.nested overrides, got: %+v", overrides)
	}
	if !hasGitConfigOverride(overrides, "diff.subdiff.textconv", "") {
		t.Fatalf("expected diff.subdiff.textconv override, got: %+v", overrides)
	}
	if hasGitConfigOverride(overrides, "filter.outside_dir.clean", "") {
		t.Fatalf("must not follow symlinked directory outside .git/modules, got: %+v", overrides)
	}
	if hasGitConfigOverride(overrides, "filter.outside_file.clean", "") {
		t.Fatalf("must not follow symlinked config file outside .git/modules, got: %+v", overrides)
	}
	if hasGitConfigOverride(overrides, "filter.too_deep.clean", "") {
		t.Fatalf("must respect maxGitModulesWalkDepth bound, got: %+v", overrides)
	}
}

func TestFlattenSearchResultsBoundaryCases(t *testing.T) {
	t.Run("nil and empty return non-nil empty slice", func(t *testing.T) {
		got, truncated := flattenSearchResults[string](nil, 10)
		if got == nil || len(got) != 0 || truncated {
			t.Fatalf("nil input: got=%#v truncated=%v, want non-nil empty slice and false", got, truncated)
		}
		got, truncated = flattenSearchResults([][]string{{}, nil, {}}, 10)
		if got == nil || len(got) != 0 || truncated {
			t.Fatalf("empty batches: got=%#v truncated=%v, want non-nil empty slice and false", got, truncated)
		}
	})

	t.Run("under exact and over maxCount", func(t *testing.T) {
		perFile := [][]int{{1, 2}, {}, {3, 4}}

		got, truncated := flattenSearchResults(perFile, 5)
		if truncated || len(got) != 4 || got[0] != 1 || got[3] != 4 {
			t.Fatalf("under limit: got=%v truncated=%v", got, truncated)
		}

		got, truncated = flattenSearchResults(perFile, 4)
		if truncated || len(got) != 4 || got[0] != 1 || got[3] != 4 {
			t.Fatalf("exact limit: got=%v truncated=%v, want [1 2 3 4] false", got, truncated)
		}

		got, truncated = flattenSearchResults(perFile, 3)
		if !truncated || len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 3 {
			t.Fatalf("over limit: got=%v truncated=%v, want [1 2 3] true", got, truncated)
		}
	})

	t.Run("zero and negative maxCount", func(t *testing.T) {
		got, truncated := flattenSearchResults([][]int{{}}, 0)
		if got == nil || len(got) != 0 || truncated {
			t.Fatalf("maxCount=0 empty: got=%#v truncated=%v, want [] false", got, truncated)
		}

		got, truncated = flattenSearchResults([][]int{{1}}, 0)
		if got == nil || len(got) != 0 || !truncated {
			t.Fatalf("maxCount=0 non-empty: got=%#v truncated=%v, want [] true", got, truncated)
		}

		got, truncated = flattenSearchResults([][]int{{1}}, -5)
		if got == nil || len(got) != 0 || !truncated {
			t.Fatalf("maxCount=-5 non-empty: got=%#v truncated=%v, want [] true", got, truncated)
		}
	})
}

func TestGrepFnSwappedArgsError(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "sample.go"), []byte("package sample\n\nfunc targetFn() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}

	res := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code:     `fs.grepFn("sample.go", "targetFn")`,
	})
	if res.Error == "" {
		t.Fatalf("expected TypeError for swapped fs.grepFn args, got nil error")
	}
	wantSubstr := `fs.grepFn: globPattern "targetFn" matched 0 files, while first arg "sample.go" is an existing path — arguments look swapped; signature is fs.grepFn(regex, globOrOpts?, optsOrMaxFns?)`
	if !strings.Contains(res.Error, wantSubstr) {
		t.Fatalf("expected error containing %q, got %q", wantSubstr, res.Error)
	}
}

func TestGitPathAndPathsResolution(t *testing.T) {
	ws := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = ws
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}

	runGit("init")
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("alpha-v1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "b.txt"), []byte("beta-v1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.txt", "b.txt")
	runGit("commit", "-m", "commit-initial")

	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("alpha-v2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.txt")
	runGit("commit", "-m", "commit-a-only")

	// Uncommitted edits to both files for git.diff filtering.
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("alpha-v3\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "b.txt"), []byte("beta-v2\n"), 0644); err != nil {
		t.Fatal(err)
	}

	t.Run("git.diff filters by path and paths", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code:     `({ single: git.diff({ path: "a.txt" }), multi: git.diff({ paths: ["b.txt"] }) })`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		m, ok := res.Result.(map[string]any)
		if !ok {
			t.Fatalf("expected map result, got %T", res.Result)
		}
		single, _ := m["single"].(string)
		multi, _ := m["multi"].(string)
		if !strings.Contains(single, "alpha-v3") || strings.Contains(single, "beta-v2") {
			t.Fatalf("git.diff path filter mismatch: %q", single)
		}
		if !strings.Contains(multi, "beta-v2") || strings.Contains(multi, "alpha-v3") {
			t.Fatalf("git.diff paths filter mismatch: %q", multi)
		}
	})

	t.Run("git.log filters by path and validates ref before path resolution", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code:     `git.log({ paths: ["b.txt"] })`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		out, _ := res.Result.(string)
		if !strings.Contains(out, "commit-initial") || strings.Contains(out, "commit-a-only") {
			t.Fatalf("git.log paths filter mismatch: %q", out)
		}

		// Invalid rev must fail validateGitRef before resolvePath rejects "../outside".
		badRef := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code:     `git.log({ rev: "--bad-flag", path: "../outside" })`,
		})
		if badRef.Error == "" || strings.Contains(badRef.Error, "escapes workspace root") {
			t.Fatalf("expected validateGitRef error before path resolution, got: %q", badRef.Error)
		}
	})

	t.Run("git.show filters by path and rejects escaping path", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code:     `git.show("HEAD", { path: "a.txt" })`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		out, _ := res.Result.(string)
		if !strings.Contains(out, "alpha-v2") {
			t.Fatalf("git.show path filter mismatch: %q", out)
		}

		escaped := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code:     `git.show("HEAD", { paths: ["../outside"] })`,
		})
		if escaped.Error == "" || !strings.Contains(escaped.Error, "escapes workspace root") {
			t.Fatalf("expected workspace escape error for git.show paths, got: %q", escaped.Error)
		}

		badRef := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code:     `git.show("--bad-flag", { path: "../outside" })`,
		})
		if badRef.Error == "" || strings.Contains(badRef.Error, "escapes workspace root") {
			t.Fatalf("expected validateGitRef error before path resolution in git.show, got: %q", badRef.Error)
		}
	})
}

func TestReadAndReadLinesClampingEdgeCases(t *testing.T) {
	ws := t.TempDir()
	content := "line1\nline2\nline3"
	if err := os.WriteFile(filepath.Join(ws, "notes.txt"), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	res := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code: `({
			fullRead: fs.read("notes.txt"),
			undefRead: fs.read("notes.txt", undefined, undefined),
			clampedRead: fs.read("notes.txt", -10, 999),
			invertedRead: fs.read("notes.txt", 3, 2),
			pastEndRead: fs.read("notes.txt", 10, 20),
			onlyEndRead: fs.read("notes.txt", undefined, 2),
			fullNumbered: fs.readLines("notes.txt"),
			clampedNumbered: fs.readLines("notes.txt", 0, 2),
			invertedNumbered: fs.readLines("notes.txt", 4, 2),
			sliceNumbered: fs.readLines("notes.txt", 2, 10),
		})`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	got, ok := res.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", res.Result)
	}

	checks := map[string]string{
		"fullRead":         "line1\nline2\nline3",
		"undefRead":        "line1\nline2\nline3",
		"clampedRead":      "line1\nline2\nline3",
		"invertedRead":     "",
		"pastEndRead":      "",
		"onlyEndRead":      "line1\nline2",
		"fullNumbered":     "   1: line1\n   2: line2\n   3: line3",
		"clampedNumbered":  "   1: line1\n   2: line2",
		"invertedNumbered": "",
		"sliceNumbered":    "   2: line2\n   3: line3",
	}
	for k, want := range checks {
		val, _ := got[k].(string)
		if val != want {
			t.Errorf("%s: got %q, want %q", k, val, want)
		}
	}

	// Verify exact missing-path TypeError messages for both handlers.
	for _, tc := range []struct {
		code string
		want string
	}{
		{`fs.read()`, "fs.read(path, startLine?, endLine?) requires path"},
		{`fs.readLines()`, "fs.readLines(path, startLine?, endLine?) requires path"},
	} {
		errRes := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: tc.code})
		if errRes.Error == "" || !strings.Contains(errRes.Error, tc.want) {
			t.Errorf("%s: expected error containing %q, got %q", tc.code, tc.want, errRes.Error)
		}
	}
}

func TestRunGitBoundedOutputAndEarlyMaxLines(t *testing.T) {
	ws := t.TempDir()
	runGitHelper(t, ws, "init")

	// Create a highly compressible >64 MiB file (70 MiB of repeated lines),
	// commit it, and remove it from the working tree so it only lives in .git/objects.
	largePath := filepath.Join(ws, "large.txt")
	f, err := os.Create(largePath)
	if err != nil {
		t.Fatal(err)
	}
	line := []byte(strings.Repeat("a", 63) + "\n") // 64 bytes per line
	chunk := make([]byte, 0, 1<<20)
	for len(chunk) < 1<<20 {
		chunk = append(chunk, line...)
	}
	const largeSizeMiB = 70
	for range largeSizeMiB {
		if _, err := f.Write(chunk); err != nil {
			f.Close()
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	runGitHelper(t, ws, "add", "large.txt")
	runGitHelper(t, ws, "commit", "-m", "commit large compressible blob")
	if err := os.Remove(largePath); err != nil {
		t.Fatal(err)
	}

	t.Run("git.show exceeding maxReadBytesPerExec fails with read quota error", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code:     `const s = git.show("HEAD:large.txt"); print("LEN=" + s.length);`,
		})
		if res.Error == "" {
			t.Fatalf("expected read quota error for 70 MiB blob, got stdout=%q result=%#v", res.Stdout, res.Result)
		}
		if !strings.Contains(res.Error, "file read byte quota exceeded") {
			t.Fatalf("expected 'file read byte quota exceeded' error, got: %q", res.Error)
		}
		if strings.Contains(res.Stdout, "LEN=") {
			t.Fatalf("expected git.show to abort before printing LEN, got stdout=%q", res.Stdout)
		}
	})

	t.Run("git.show with maxLines=1 stops early without hitting read quota", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code:     `git.show("HEAD:large.txt", { maxLines: 1 })`,
		})
		if res.Error != "" {
			t.Fatalf("expected git.show with maxLines=1 to succeed, got error: %s", res.Error)
		}
		out, ok := res.Result.(string)
		if !ok {
			t.Fatalf("expected string result, got %T", res.Result)
		}
		wantPrefix := strings.Repeat("a", 63) + "\n... [truncated: showed 1/"
		if !strings.HasPrefix(out, wantPrefix) {
			t.Fatalf("unexpected git.show maxLines=1 output: %q", out)
		}
	})

	t.Run("git.status inherits bounded runner and works normally", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code:     `git.status()`,
		})
		if res.Error != "" {
			t.Fatalf("git.status failed: %s", res.Error)
		}
		out, _ := res.Result.(string)
		if !strings.Contains(out, "D large.txt") {
			t.Fatalf("expected deleted large.txt in git.status, got: %q", out)
		}
	})

	t.Run("large git stderr is capped while keeping error readable", func(t *testing.T) {
		fakeBin := t.TempDir()
		fakeGit := filepath.Join(fakeBin, "git")
		script := "#!/bin/sh\n" +
			"printf 'fatal: readable stderr header\\n' >&2\n" +
			"awk 'BEGIN { s = sprintf(\"%01023d\", 0); for (i = 0; i < 100; i++) print s > \"/dev/stderr\" }'\n" +
			"exit 128\n"
		if err := os.WriteFile(fakeGit, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

		sb := &sandbox{ctx: context.Background(), root: ws, ledger: newExecLedger()}
		_, err := sb.runGit("status", "--short")
		if err == nil {
			t.Fatalf("expected fake git to fail")
		}
		msg := err.Error()
		if !strings.Contains(msg, "fatal: readable stderr header") {
			t.Fatalf("expected readable stderr header, got prefix: %q", msg[:min(len(msg), 200)])
		}
		if !strings.Contains(msg, "stderr truncated") {
			t.Fatalf("expected stderr truncation notice for >%d-byte stderr, got len=%d", maxGitStderrBytes, len(msg))
		}
		if len(msg) > maxGitStderrBytes+256 {
			t.Fatalf("expected capped stderr message length <= %d, got %d", maxGitStderrBytes+256, len(msg))
		}
	})
}

func TestRunShellCmdRawBoundedOutput(t *testing.T) {
	ws := t.TempDir()
	// Emit ~3 MiB (> maxJobOutputBytes = 2 MiB) to both stdout and stderr via synchronous sh.run.
	cmd := `awk 'BEGIN { s = sprintf("%01023d", 0); for (i = 0; i < 3200; i++) { print s; print s > "/dev/stderr" } }'`

	t.Run("runShellCmdRaw caps stdout and stderr at maxJobOutputBytes", func(t *testing.T) {
		code, stdout, stderr, timedOut := runShellCmdRaw(context.Background(), ws, cmd, "")
		if timedOut {
			t.Fatalf("unexpected timeout")
		}
		if code != 0 {
			t.Fatalf("expected exit code 0, got %d", code)
		}
		if len(stdout) != maxJobOutputBytes {
			t.Fatalf("expected stdout capped at %d bytes, got %d", maxJobOutputBytes, len(stdout))
		}
		if len(stderr) != maxJobOutputBytes {
			t.Fatalf("expected stderr capped at %d bytes, got %d", maxJobOutputBytes, len(stderr))
		}
	})

	t.Run("sh.run caps large synchronous output and preserves exit code", func(t *testing.T) {
		allowShell := true
		res := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowShell,
			Code: fmt.Sprintf(`
				const r = sh.run(%q);
				({ code: r.code, outLen: r.stdout.length, errLen: r.stderr.length });
			`, cmd),
		})
		if res.Error != "" {
			t.Fatalf("sh.run failed: %s", res.Error)
		}
		m, ok := res.Result.(map[string]any)
		if !ok {
			t.Fatalf("expected map result, got %#v", res.Result)
		}
		if m["code"] != int64(0) {
			t.Fatalf("expected exit code 0, got %#v", m["code"])
		}
		if m["outLen"] != int64(maxJobOutputBytes) {
			t.Fatalf("expected outLen=%d, got %#v", maxJobOutputBytes, m["outLen"])
		}
		if m["errLen"] != int64(maxJobOutputBytes) {
			t.Fatalf("expected errLen=%d, got %#v", maxJobOutputBytes, m["errLen"])
		}
	})
}

func TestQuotaBoundedWriterEdgeCases(t *testing.T) {
	t.Run("exact maxLines with trailing blank lines does not trigger truncation", func(t *testing.T) {
		canceled := false
		w := &quotaBoundedWriter{
			maxBytes: 1024,
			maxLines: 2,
			cancel:   func() { canceled = true },
		}
		if _, err := w.Write([]byte("line1\nline2\n\n")); err != nil {
			t.Fatalf("unexpected write error: %v", err)
		}
		qErr, linesExceeded := w.status()
		if qErr != nil || linesExceeded || canceled {
			t.Fatalf("expected no truncation/cancel, got qErr=%v linesExceeded=%v canceled=%v", qErr, linesExceeded, canceled)
		}
		if got := strings.TrimSpace(w.String()); got != "line1\nline2" {
			t.Fatalf("unexpected content: %q", got)
		}
	})

	t.Run("leading whitespace skipped and blank inner line preserved when maxLines exceeded", func(t *testing.T) {
		canceled := false
		w := &quotaBoundedWriter{
			maxBytes: 1024,
			maxLines: 2,
			cancel:   func() { canceled = true },
		}
		_, err := w.Write([]byte("\n\nline1\n\nline3\n"))
		if !errors.Is(err, errStreamLinesExceeded) {
			t.Fatalf("expected errStreamLinesExceeded, got %v", err)
		}
		qErr, linesExceeded := w.status()
		if qErr != nil || !linesExceeded || !canceled {
			t.Fatalf("expected linesExceeded+canceled, got qErr=%v linesExceeded=%v canceled=%v", qErr, linesExceeded, canceled)
		}
		if got := strings.TrimSuffix(w.String(), "\n"); got != "line1\n" {
			t.Fatalf("unexpected buffered content: %q", got)
		}
	})

	t.Run("single line exceeding byte cap cancels and returns quota error", func(t *testing.T) {
		canceled := false
		w := &quotaBoundedWriter{
			maxBytes: 32,
			maxLines: 1,
			cancel:   func() { canceled = true },
		}
		_, err := w.Write([]byte(strings.Repeat("z", 64)))
		if err == nil || !strings.Contains(err.Error(), "output byte limit exceeded") {
			t.Fatalf("expected output byte limit error, got %v", err)
		}
		if !canceled {
			t.Fatalf("expected cancel to be called on byte limit overflow")
		}
	})
}

func TestFsEditFollowedByShellRunReportsPostShellNetDiff(t *testing.T) {
	cases := []struct {
		name string
		code string
	}{
		{
			name: "sh.run",
			code: `
				fs.edit("target.txt", "beta", "BETA_EDIT");
				const r = sh.run("printf 'alpha\\nSHELL_MOD\\ngamma\\n' > target.txt");
				if (r.code !== 0) throw new Error("sh.run failed: " + r.stderr);
			`,
		},
		{
			name: "sh.parallel",
			code: `
				fs.edit("target.txt", "beta", "BETA_EDIT");
				const r = sh.parallel(["printf 'alpha\\nSHELL_MOD\\ngamma\\n' > target.txt"]);
				if (r[0].code !== 0) throw new Error("sh.parallel failed: " + r[0].stderr);
			`,
		},
		{
			name: "sh.checkAll",
			code: `
				fs.edit("target.txt", "beta", "BETA_EDIT");
				const r = sh.checkAll(["printf 'alpha\\nSHELL_MOD\\ngamma\\n' > target.txt"]);
				if (!r.ok) throw new Error("sh.checkAll failed");
			`,
		},
		{
			name: "sh.spawn_edit_wait",
			code: `
				const job = sh.spawn("sleep 0.15; printf 'alpha\\nSHELL_MOD\\ngamma\\n' > target.txt");
				fs.edit("target.txt", "beta", "BETA_EDIT");
				fs.commit();
				const r = sh.wait(job.jobId, 5000);
				if (r.code !== 0) throw new Error("sh.wait failed: " + r.stderr);
			`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			if err := os.WriteFile(filepath.Join(ws, "target.txt"), []byte("alpha\nbeta\ngamma\n"), 0644); err != nil {
				t.Fatal(err)
			}
			allowShell := true
			res := runCodeExec(ExecRequest{
				Cwd:        ws,
				AllowShell: &allowShell,
				DiffMode:   "full",
				Code:       tc.code,
			})
			if res.Error != "" {
				t.Fatalf("unexpected error: %s", res.Error)
			}
			if len(res.EditedFiles) != 1 || res.EditedFiles[0] != "target.txt" {
				t.Fatalf("unexpected EditedFiles: %#v", res.EditedFiles)
			}
			if len(res.Diffs) != 1 {
				t.Fatalf("expected 1 diff, got %d: %#v", len(res.Diffs), res.Diffs)
			}
			if !strings.Contains(res.Diffs[0], "+SHELL_MOD") || !strings.Contains(res.Diffs[0], "-beta") {
				t.Fatalf("expected post-shell net diff with +SHELL_MOD and -beta, got:\n%s", res.Diffs[0])
			}
			if strings.Contains(res.Diffs[0], "BETA_EDIT") {
				t.Fatalf("diff should reflect post-shell disk bytes, not stale pre-shell edit:\n%s", res.Diffs[0])
			}
		})
	}
}

func TestFsEditSameFileTwiceInAtomicRun(t *testing.T) {
	ws := t.TempDir()
	orig := "line1\nline2\nline3\n"
	target := filepath.Join(ws, "repeat.txt")
	if err := os.WriteFile(target, []byte(orig), 0644); err != nil {
		t.Fatal(err)
	}
	allowShell := false
	res := runCodeExec(ExecRequest{
		Cwd:        ws,
		AllowShell: &allowShell,
		DiffMode:   "full",
		Code: `
			const e1 = fs.edit("repeat.txt", "line1", "LINE1");
			const e2 = fs.edit("repeat.txt", "line3", "LINE3");
			({ e1Changed: e1.changed, e2Changed: e2.changed });
		`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	gotDisk, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotDisk) != "LINE1\nline2\nLINE3\n" {
		t.Fatalf("unexpected disk content: %q", string(gotDisk))
	}
	if len(res.EditedFiles) != 1 || res.EditedFiles[0] != "repeat.txt" {
		t.Fatalf("unexpected EditedFiles: %#v", res.EditedFiles)
	}
	if len(res.Diffs) != 1 {
		t.Fatalf("expected 1 net diff, got %d: %#v", len(res.Diffs), res.Diffs)
	}
	diff := res.Diffs[0]
	for _, want := range []string{"-line1", "+LINE1", "-line3", "+LINE3"} {
		if !strings.Contains(diff, want) {
			t.Fatalf("expected net diff to contain %q, got:\n%s", want, diff)
		}
	}
}

func setupBulk50KBWorkspace(tb testing.TB, count int) (string, []string) {
	tb.Helper()
	ws := tb.TempDir()
	dir := filepath.Join(ws, "a", "b", "c", "d")
	if err := os.MkdirAll(dir, 0755); err != nil {
		tb.Fatal(err)
	}
	// ~50 KB file with a marker on line 2.
	line := strings.Repeat("x", 99) + "\n"
	body := "header\nMARKER_A\n" + strings.Repeat(line, 500)
	rels := make([]string, count)
	for i := range count {
		rel := fmt.Sprintf("a/b/c/d/file_%02d.txt", i)
		rels[i] = rel
		if err := os.WriteFile(filepath.Join(ws, filepath.FromSlash(rel)), []byte(body), 0644); err != nil {
			tb.Fatal(err)
		}
	}
	return ws, rels
}

func benchmarkCodeExecFsEditBulk(b *testing.B, count int) {
	ws, rels := setupBulk50KBWorkspace(b, count)
	allowShell := false
	buildCode := func(from, to string) string {
		var sb strings.Builder
		for _, rel := range rels {
			fmt.Fprintf(&sb, "fs.edit(%q, %q, %q);\n", rel, from, to)
		}
		return sb.String()
	}
	codeAtoB := buildCode("MARKER_A", "MARKER_B")
	codeBtoA := buildCode("MARKER_B", "MARKER_A")

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		code := codeAtoB
		if i%2 == 1 {
			code = codeBtoA
		}
		res := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowShell,
			Code:       code,
		})
		if res.Error != "" {
			b.Fatalf("runCodeExec failed: %s", res.Error)
		}
		if len(res.EditedFiles) != count {
			b.Fatalf("expected %d edited files, got %d", count, len(res.EditedFiles))
		}
	}
}

func BenchmarkCodeExecFsEdit_10x50KB(b *testing.B) {
	benchmarkCodeExecFsEditBulk(b, 10)
}

func BenchmarkCodeExecFsEdit_50x50KB(b *testing.B) {
	benchmarkCodeExecFsEditBulk(b, 50)
}

func setupBulkGoWorkspace(tb testing.TB, count int) (string, []string) {
	tb.Helper()
	src, err := os.ReadFile("readfn.go")
	if err != nil {
		tb.Fatalf("read readfn.go fixture: %v", err)
	}
	ws := tb.TempDir()
	dir := filepath.Join(ws, "a", "b", "c", "d")
	if err := os.MkdirAll(dir, 0755); err != nil {
		tb.Fatal(err)
	}
	body := append([]byte("// MARKER_A\n"), src...)
	rels := make([]string, count)
	for i := range count {
		rel := fmt.Sprintf("a/b/c/d/file_%03d.go", i)
		rels[i] = rel
		if err := os.WriteFile(filepath.Join(ws, filepath.FromSlash(rel)), body, 0644); err != nil {
			tb.Fatal(err)
		}
	}
	return ws, rels
}

func benchmarkCodeExecFsEditBulkGo(b *testing.B, count int, diffMode string) {
	ws, rels := setupBulkGoWorkspace(b, count)
	allowShell := false
	buildCode := func(from, to string) string {
		var sb strings.Builder
		for _, rel := range rels {
			fmt.Fprintf(&sb, "fs.edit(%q, %q, %q);\n", rel, from, to)
		}
		return sb.String()
	}
	codeAtoB := buildCode("// MARKER_A", "// MARKER_B")
	codeBtoA := buildCode("// MARKER_B", "// MARKER_A")

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		code := codeAtoB
		if i%2 == 1 {
			code = codeBtoA
		}
		res := runCodeExec(ExecRequest{
			Cwd:        ws,
			DiffMode:   diffMode,
			AllowShell: &allowShell,
			Code:       code,
		})
		if res.Error != "" {
			b.Fatalf("runCodeExec failed: %s", res.Error)
		}
		if len(res.EditedFiles) != count {
			b.Fatalf("expected %d edited files, got %d", count, len(res.EditedFiles))
		}
		if len(res.SyntaxWarnings) != 0 {
			b.Fatalf("expected 0 syntax warnings on valid Go files, got %v", res.SyntaxWarnings)
		}
	}
}

func BenchmarkCodeExecFsEdit_Go_50x48KB_Auto(b *testing.B) {
	benchmarkCodeExecFsEditBulkGo(b, 50, "auto")
}

func BenchmarkCodeExecFsEdit_Go_50x48KB_None(b *testing.B) {
	benchmarkCodeExecFsEditBulkGo(b, 50, "none")
}

func BenchmarkCodeExecFsEdit_Go_100x48KB_Auto(b *testing.B) {
	benchmarkCodeExecFsEditBulkGo(b, 100, "auto")
}

func BenchmarkCodeExecFsEditLines_10x50KB(b *testing.B) {
	ws, rels := setupBulk50KBWorkspace(b, 10)
	allowShell := false
	buildCode := func(rep string) string {
		var sb strings.Builder
		for _, rel := range rels {
			fmt.Fprintf(&sb, "fs.editLines(%q, 2, 2, %q);\n", rel, rep)
		}
		return sb.String()
	}
	codeA := buildCode("MARKER_B")
	codeB := buildCode("MARKER_A")

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		code := codeA
		if i%2 == 1 {
			code = codeB
		}
		res := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowShell,
			Code:       code,
		})
		if res.Error != "" {
			b.Fatalf("runCodeExec failed: %s", res.Error)
		}
		if len(res.EditedFiles) != 10 {
			b.Fatalf("expected 10 edited files, got %d", len(res.EditedFiles))
		}
	}
}

func TestGitConfigBoundedRegularFileReadsFailClosed(t *testing.T) {
	initRepo := func(t *testing.T) string {
		t.Helper()
		repo := t.TempDir()
		runGitHelper(t, repo, "init")
		return repo
	}

	appendInclude := func(t *testing.T, repo, target string) {
		t.Helper()
		cfgPath := filepath.Join(repo, ".git", "config")
		cur, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		extra := fmt.Sprintf("\n[include]\n\tpath = %s\n", target)
		if err := os.WriteFile(cfgPath, append(cur, []byte(extra)...), 0644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("include_fifo_in_workspace_fails_fast", func(t *testing.T) {
		repo := initRepo(t)
		fifoPath := filepath.Join(repo, ".git", "inert-fifo")
		if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
			t.Fatalf("mkfifo failed: %v", err)
		}
		appendInclude(t, repo, "inert-fifo")

		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:            repo,
			ConfiguredRoot: repo,
			ReadOnly:       true,
			TimeoutMs:      500,
			Code:           `print(git.status())`,
		})
		elapsed := time.Since(start)
		if res.Error == "" || !strings.Contains(res.Error, "not a regular file") {
			t.Fatalf("expected non-regular file error, got: %q", res.Error)
		}
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("expected fast fail-closed on FIFO, took %v", elapsed)
		}

		// Also verify boundaryRoot == "" still rejects FIFOs without hanging.
		if _, err := collectDangerousGitConfigOverrides(context.Background(), repo, ""); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular file error with empty boundaryRoot, got: %v", err)
		}
	})

	t.Run("include_out_of_workspace_path_fails_closed", func(t *testing.T) {
		repo := initRepo(t)
		outsideDir := t.TempDir()
		outsideCfg := filepath.Join(outsideDir, "outside.cfg")
		if err := os.WriteFile(outsideCfg, []byte("[core]\n\tbare = false\n"), 0644); err != nil {
			t.Fatal(err)
		}
		appendInclude(t, repo, outsideCfg)

		res := runCodeExec(ExecRequest{
			Cwd:            repo,
			ConfiguredRoot: repo,
			ReadOnly:       true,
			TimeoutMs:      500,
			Code:           `print(git.status())`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "escapes workspace root") {
			t.Fatalf("expected workspace escape error, got: %q", res.Error)
		}
	})

	t.Run("include_symlink_escaping_workspace_fails_closed", func(t *testing.T) {
		repo := initRepo(t)
		outsideDir := t.TempDir()
		outsideCfg := filepath.Join(outsideDir, "secret.cfg")
		if err := os.WriteFile(outsideCfg, []byte("[core]\n\tbare = false\n"), 0644); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(repo, ".git", "escape-link.cfg")
		if err := os.Symlink(outsideCfg, linkPath); err != nil {
			t.Fatal(err)
		}
		appendInclude(t, repo, "escape-link.cfg")

		res := runCodeExec(ExecRequest{
			Cwd:            repo,
			ConfiguredRoot: repo,
			ReadOnly:       true,
			TimeoutMs:      500,
			Code:           `print(git.status())`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "escapes workspace root") {
			t.Fatalf("expected workspace escape error for symlink, got: %q", res.Error)
		}
	})

	t.Run("include_dev_zero_fails_closed_even_without_boundary", func(t *testing.T) {
		if _, err := os.Stat("/dev/zero"); err != nil {
			t.Skip("/dev/zero not available")
		}
		repo := initRepo(t)
		appendInclude(t, repo, "/dev/zero")

		start := time.Now()
		if _, err := collectDangerousGitConfigOverrides(context.Background(), repo, ""); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular file error for /dev/zero with empty boundaryRoot, got: %v", err)
		}
		if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
			t.Fatalf("expected fast fail-closed on /dev/zero, took %v", elapsed)
		}
	})

	t.Run("include_oversized_single_file_fails_closed", func(t *testing.T) {
		repo := initRepo(t)
		bigCfg := filepath.Join(repo, ".git", "big.cfg")
		payload := make([]byte, maxGitConfigFileBytes+1)
		for i := range payload {
			payload[i] = '#'
		}
		if err := os.WriteFile(bigCfg, payload, 0644); err != nil {
			t.Fatal(err)
		}
		appendInclude(t, repo, "big.cfg")

		res := runCodeExec(ExecRequest{
			Cwd:            repo,
			ConfiguredRoot: repo,
			ReadOnly:       true,
			TimeoutMs:      500,
			Code:           `print(git.status())`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "exceeds size limit") {
			t.Fatalf("expected per-file size limit error, got: %q", res.Error)
		}
	})

	t.Run("include_oversized_total_budget_fails_closed", func(t *testing.T) {
		repo := initRepo(t)
		chunkSize := maxGitConfigFileBytes - 1024
		payload := make([]byte, chunkSize)
		for i := range payload {
			payload[i] = '#'
		}
		// 5 files * ~255 KiB > 1 MiB total budget.
		for i := range 5 {
			name := fmt.Sprintf("part%d.cfg", i)
			if err := os.WriteFile(filepath.Join(repo, ".git", name), payload, 0644); err != nil {
				t.Fatal(err)
			}
			appendInclude(t, repo, name)
		}

		if _, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo); err == nil || !strings.Contains(err.Error(), "total size exceeds limit") {
			t.Fatalf("expected total size limit error, got: %v", err)
		}
	})

	t.Run("cancelled_context_fails_closed", func(t *testing.T) {
		repo := initRepo(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		if _, err := collectDangerousGitConfigOverrides(ctx, repo, repo); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled error, got: %v", err)
		}
	})

	t.Run("commondir_fifo_fails_closed", func(t *testing.T) {
		repo := initRepo(t)
		commondirPath := filepath.Join(repo, ".git", "commondir")
		if err := syscall.Mkfifo(commondirPath, 0600); err != nil {
			t.Fatalf("mkfifo failed: %v", err)
		}

		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:            repo,
			ConfiguredRoot: repo,
			ReadOnly:       true,
			TimeoutMs:      500,
			Code:           `print(git.status())`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "not a regular file") {
			t.Fatalf("expected non-regular file error on commondir FIFO, got: %q", res.Error)
		}
		if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
			t.Fatalf("expected fast fail-closed on commondir FIFO, took %v", elapsed)
		}
	})

	t.Run("dotgit_pointer_fifo_fails_closed", func(t *testing.T) {
		ws := t.TempDir()
		dotGit := filepath.Join(ws, ".git")
		if err := syscall.Mkfifo(dotGit, 0600); err != nil {
			t.Fatalf("mkfifo failed: %v", err)
		}

		start := time.Now()
		res := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			ReadOnly:       true,
			TimeoutMs:      500,
			Code:           `print(git.status())`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "not a regular file") {
			t.Fatalf("expected non-regular file error on .git FIFO, got: %q", res.Error)
		}
		if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
			t.Fatalf("expected fast fail-closed on .git FIFO, took %v", elapsed)
		}
	})
}

func TestGitMetadataContainmentBlocksEscapes(t *testing.T) {
	setConfiguredRoot("")
	setServerDefaultCwd("")
	t.Cleanup(func() {
		setConfiguredRoot("")
		setServerDefaultCwd("")
	})
	t.Setenv("CODE_MODE_CWD", "")

	base := t.TempDir()
	outsideRepo := filepath.Join(base, "outside-repo")
	if err := os.MkdirAll(outsideRepo, 0755); err != nil {
		t.Fatal(err)
	}
	const canary = "OUTSIDE_REPO_CANARY_847291"
	runGitHelper(t, outsideRepo, "init")
	if err := os.WriteFile(filepath.Join(outsideRepo, "canary.txt"), []byte(canary+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGitHelper(t, outsideRepo, "add", "canary.txt")
	runGitHelper(t, outsideRepo, "commit", "-m", "Add outside canary "+canary)

	outsideHead, err := os.ReadFile(filepath.Join(outsideRepo, ".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}

	makeWS := func(name string) string {
		ws := filepath.Join(base, name)
		if err := os.MkdirAll(ws, 0755); err != nil {
			t.Fatal(err)
		}
		return ws
	}

	// WS1: .git file with relative gitdir: pointing outside configuredRoot
	wsGitdirRel := makeWS("ws-gitdir-rel")
	if err := os.WriteFile(filepath.Join(wsGitdirRel, ".git"), []byte("gitdir: ../outside-repo/.git\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// WS1b: .git file with absolute gitdir: pointing outside configuredRoot
	wsGitdirAbs := makeWS("ws-gitdir-abs")
	if err := os.WriteFile(filepath.Join(wsGitdirAbs, ".git"), []byte("gitdir: "+filepath.Join(outsideRepo, ".git")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// WS2: .git symlink pointing outside configuredRoot
	wsSymlink := makeWS("ws-symlink")
	if err := os.Symlink("../outside-repo/.git", filepath.Join(wsSymlink, ".git")); err != nil {
		t.Fatal(err)
	}

	// WS3: .git directory with commondir pointing outside configuredRoot (relative)
	wsCommonRel := makeWS("ws-commondir-rel")
	if err := os.MkdirAll(filepath.Join(wsCommonRel, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsCommonRel, ".git", "HEAD"), outsideHead, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsCommonRel, ".git", "commondir"), []byte("../../outside-repo/.git\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// WS3b: .git directory with commondir pointing outside configuredRoot (absolute)
	wsCommonAbs := makeWS("ws-commondir-abs")
	if err := os.MkdirAll(filepath.Join(wsCommonAbs, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsCommonAbs, ".git", "HEAD"), outsideHead, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsCommonAbs, ".git", "commondir"), []byte(filepath.Join(outsideRepo, ".git")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// WS4: Chained gitdir: indirection escaping configuredRoot
	wsChained := makeWS("ws-chained-gitdir")
	if err := os.MkdirAll(filepath.Join(wsChained, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsChained, ".git"), []byte("gitdir: sub/ptr\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsChained, "sub", "ptr"), []byte("gitdir: ../../outside-repo/.git\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// WS5: Symlinked parent directory along gitdir: target path
	wsSymlinkParent := makeWS("ws-symlink-parent")
	if err := os.Symlink("../outside-repo", filepath.Join(wsSymlinkParent, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsSymlinkParent, ".git"), []byte("gitdir: link/.git\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// WS6: objects/info/alternates pointing outside configuredRoot
	wsAlternates := makeWS("ws-alternates")
	runGitHelper(t, wsAlternates, "init")
	if err := os.MkdirAll(filepath.Join(wsAlternates, ".git", "objects", "info"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsAlternates, ".git", "objects", "info", "alternates"), []byte(filepath.Join(outsideRepo, ".git", "objects")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// WS7: Bare-like repo with commondir pointing outside configuredRoot
	wsBareCommon := makeWS("ws-bare-commondir")
	if err := os.WriteFile(filepath.Join(wsBareCommon, "HEAD"), outsideHead, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsBareCommon, "commondir"), []byte("../outside-repo/.git\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// WS8: Chained gitdir: through in-workspace symlink + .. escape
	wsChainedSymlinkDotDot := makeWS("ws-chained-symlink-dotdot")
	if err := os.MkdirAll(filepath.Join(wsChainedSymlinkDotDot, "a", "b", "c"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(wsChainedSymlinkDotDot, filepath.Join(wsChainedSymlinkDotDot, "a", "b", "c", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsChainedSymlinkDotDot, ".git"), []byte("gitdir: a/b/c/link/ptr\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsChainedSymlinkDotDot, "ptr"), []byte("gitdir: ../outside-repo/.git\n"), 0644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		ws   string
	}{
		{name: "gitdir_relative", ws: wsGitdirRel},
		{name: "gitdir_absolute", ws: wsGitdirAbs},
		{name: "dotgit_symlink", ws: wsSymlink},
		{name: "commondir_relative", ws: wsCommonRel},
		{name: "commondir_absolute", ws: wsCommonAbs},
		{name: "chained_gitdir", ws: wsChained},
		{name: "chained_symlink_dotdot_gitdir", ws: wsChainedSymlinkDotDot},
		{name: "symlinked_parent_gitdir", ws: wsSymlinkParent},
		{name: "objects_alternates", ws: wsAlternates},
		{name: "bare_commondir", ws: wsBareCommon},
	}

	gitCalls := []struct {
		name string
		code string
	}{
		{name: "git.show", code: `git.show("HEAD:canary.txt")`},
		{name: "git.log", code: `git.log()`},
		{name: "git.diff", code: `git.diff()`},
		{name: "git.status", code: `git.status()`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Direct helper checks
			if got := findGitConfigPaths(tc.ws, tc.ws); len(got) != 0 {
				t.Fatalf("expected findGitConfigPaths to return nil on escaped metadata, got %v", got)
			}
			if _, err := collectDangerousGitConfigOverrides(context.Background(), tc.ws, tc.ws); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
				t.Fatalf("expected collectDangerousGitConfigOverrides containment error, got: %v", err)
			}

			for _, ro := range []bool{true, false} {
				for _, gc := range gitCalls {
					res := runCodeExec(ExecRequest{
						ConfiguredRoot: tc.ws,
						ReadOnly:       ro,
						Code:           gc.code,
					})
					if res.Error == "" || !strings.Contains(res.Error, "escapes workspace root") {
						t.Fatalf("%s (readOnly=%v): expected containment error, got err=%q stdout=%q res=%v",
							gc.name, ro, res.Error, res.Stdout, res.Result)
					}
					if strings.Contains(res.Error, canary) || strings.Contains(res.Stdout, canary) || strings.Contains(fmt.Sprint(res.Result), canary) {
						t.Fatalf("%s (readOnly=%v): leaked outside repo canary", gc.name, ro)
					}
				}
			}
		})
	}
}

func TestGitMetadataContainmentAllowsValidWorkspaces(t *testing.T) {
	setConfiguredRoot("")
	setServerDefaultCwd("")
	t.Cleanup(func() {
		setConfiguredRoot("")
		setServerDefaultCwd("")
	})
	t.Setenv("CODE_MODE_CWD", "")

	t.Run("linked_worktree_inside_workspace", func(t *testing.T) {
		ws := t.TempDir()
		mainRepo := filepath.Join(ws, "main")
		if err := os.MkdirAll(mainRepo, 0755); err != nil {
			t.Fatal(err)
		}
		runGitHelper(t, mainRepo, "init")
		if err := os.WriteFile(filepath.Join(mainRepo, "hello.txt"), []byte("worktree-inside-ok\n"), 0644); err != nil {
			t.Fatal(err)
		}
		runGitHelper(t, mainRepo, "add", "hello.txt")
		runGitHelper(t, mainRepo, "commit", "-m", "Initial worktree commit")

		wtDir := filepath.Join(ws, "wt-feature")
		runGitHelper(t, mainRepo, "worktree", "add", "-b", "feature", wtDir)

		for _, ro := range []bool{true, false} {
			res := runCodeExec(ExecRequest{
				ConfiguredRoot: ws,
				Cwd:            wtDir,
				ReadOnly:       ro,
				Code:           `({ status: git.status(), show: git.show("HEAD:hello.txt"), log: git.log(1), diff: git.diff() })`,
			})
			if res.Error != "" {
				t.Fatalf("linked worktree (readOnly=%v) failed: %s", ro, res.Error)
			}
			m, ok := res.Result.(map[string]any)
			if !ok {
				t.Fatalf("expected map result, got %T", res.Result)
			}
			if got, _ := m["show"].(string); !strings.Contains(got, "worktree-inside-ok") {
				t.Fatalf("expected worktree-inside-ok from git.show, got %q", got)
			}
			if got, _ := m["log"].(string); !strings.Contains(got, "Initial worktree commit") {
				t.Fatalf("expected commit message from git.log, got %q", got)
			}
		}

		// Config scanning should find both worktree and common configs inside ws.
		cfgPaths := findGitConfigPaths(wtDir, ws)
		if len(cfgPaths) == 0 {
			t.Fatalf("expected findGitConfigPaths to return config paths for in-workspace worktree")
		}
	})

	t.Run("bare_repo_with_commondir_inside_workspace", func(t *testing.T) {
		ws := t.TempDir()
		mainBare := filepath.Join(ws, "main.git")
		runGitHelper(t, ws, "init", "--bare", mainBare)

		linkedBare := filepath.Join(ws, "linked-bare")
		if err := os.MkdirAll(linkedBare, 0755); err != nil {
			t.Fatal(err)
		}
		headBytes, err := os.ReadFile(filepath.Join(mainBare, "HEAD"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(linkedBare, "HEAD"), headBytes, 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(linkedBare, "commondir"), []byte("../main.git\n"), 0644); err != nil {
			t.Fatal(err)
		}

		dirs, err := resolveContainedGitDirsWithFingerprint(context.Background(), linkedBare, ws, nil, nil)
		if err != nil {
			t.Fatalf("expected in-workspace bare repo with commondir to succeed, got: %v", err)
		}
		if len(dirs) == 0 || dirs[0].gitDir == "" || dirs[0].commonDir == "" {
			t.Fatalf("expected non-empty gitDir and commonDir, got: %+v", dirs)
		}
	})

	t.Run("empty_boundary_root_no_panic", func(t *testing.T) {
		ws := t.TempDir()
		runGitHelper(t, ws, "init")
		dirs, err := resolveContainedGitDirsWithFingerprint(context.Background(), ws, "", nil, nil)
		if err != nil {
			t.Fatalf("resolveContainedGitDirsWithFingerprint with empty boundaryRoot returned error: %v", err)
		}
		if len(dirs) == 0 || dirs[0].gitDir == "" {
			t.Fatalf("expected gitDir to be resolved with empty boundaryRoot")
		}
		if paths := findGitConfigPaths(ws, ""); len(paths) == 0 {
			t.Fatalf("expected findGitConfigPaths to return paths with empty boundaryRoot")
		}
		if dirs2, err := resolveContainedGitDirsWithFingerprint(context.Background(), "", "", nil, nil); err != nil || len(dirs2) != 0 {
			t.Fatalf("expected empty result for empty startDir, got %+v, err=%v", dirs2, err)
		}
	})
}

func TestGitInternalMetadataSymlinkContainment(t *testing.T) {
	setConfiguredRoot("")
	setServerDefaultCwd("")
	t.Cleanup(func() {
		setConfiguredRoot("")
		setServerDefaultCwd("")
	})
	t.Setenv("CODE_MODE_CWD", "")

	base := t.TempDir()
	outsideRepo := filepath.Join(base, "outside-repo")
	if err := os.MkdirAll(outsideRepo, 0755); err != nil {
		t.Fatal(err)
	}
	const canary = "OUTSIDE_INTERNAL_SYMLINK_CANARY_991823"
	runGitHelper(t, outsideRepo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(outsideRepo, "canary.txt"), []byte(canary+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGitHelper(t, outsideRepo, "add", "canary.txt")
	runGitHelper(t, outsideRepo, "commit", "-m", "Add outside canary "+canary)
	// Also create a second repo with packed objects & packed-refs for pack/packed-refs tests.
	outsidePacked := filepath.Join(base, "outside-packed")
	if err := os.MkdirAll(outsidePacked, 0755); err != nil {
		t.Fatal(err)
	}
	runGitHelper(t, outsidePacked, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(outsidePacked, "canary.txt"), []byte(canary+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGitHelper(t, outsidePacked, "add", "canary.txt")
	runGitHelper(t, outsidePacked, "commit", "-m", "Add packed canary "+canary)
	runGitHelper(t, outsidePacked, "gc", "--aggressive")

	// Find a loose object fanout directory (2 hex chars) in outsideRepo.
	var looseHexDir string
	objEntries, err := os.ReadDir(filepath.Join(outsideRepo, ".git", "objects"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range objEntries {
		if e.IsDir() && isGitLooseObjectFanoutDir(e.Name()) {
			looseHexDir = e.Name()
			break
		}
	}
	if looseHexDir == "" {
		t.Fatal("expected at least one loose object fanout directory in outsideRepo")
	}

	initWS := func(name string) string {
		ws := filepath.Join(base, name)
		if err := os.MkdirAll(ws, 0755); err != nil {
			t.Fatal(err)
		}
		runGitHelper(t, ws, "init", "-b", "main")
		return ws
	}

	// Case 1: Symlinked .git/objects/pack pointing outside ConfiguredRoot
	wsObjectsPack := initWS("ws-objects-pack")
	if err := os.RemoveAll(filepath.Join(wsObjectsPack, ".git", "objects", "pack")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsidePacked, ".git", "objects", "pack"), filepath.Join(wsObjectsPack, ".git", "objects", "pack")); err != nil {
		t.Fatal(err)
	}

	// Case 2: Symlinked .git/objects/<hex> loose object directory pointing outside ConfiguredRoot
	wsObjectsHex := initWS("ws-objects-hex")
	if err := os.Symlink(filepath.Join(outsideRepo, ".git", "objects", looseHexDir), filepath.Join(wsObjectsHex, ".git", "objects", looseHexDir)); err != nil {
		t.Fatal(err)
	}

	// Case 3: Symlinked file inside .git/objects/<hex>/ pointing outside ConfiguredRoot
	wsObjectsHexFile := initWS("ws-objects-hex-file")
	hexChildren, err := os.ReadDir(filepath.Join(outsideRepo, ".git", "objects", looseHexDir))
	if err != nil || len(hexChildren) == 0 {
		t.Fatalf("expected loose object inside %s: err=%v", looseHexDir, err)
	}
	if err := os.MkdirAll(filepath.Join(wsObjectsHexFile, ".git", "objects", looseHexDir), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(
		filepath.Join(outsideRepo, ".git", "objects", looseHexDir, hexChildren[0].Name()),
		filepath.Join(wsObjectsHexFile, ".git", "objects", looseHexDir, hexChildren[0].Name()),
	); err != nil {
		t.Fatal(err)
	}

	// Case 4: Symlinked .git/objects/info pointing outside ConfiguredRoot
	wsObjectsInfo := initWS("ws-objects-info")
	if err := os.RemoveAll(filepath.Join(wsObjectsInfo, ".git", "objects", "info")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsidePacked, ".git", "objects", "info"), filepath.Join(wsObjectsInfo, ".git", "objects", "info")); err != nil {
		t.Fatal(err)
	}

	// Case 5: Symlinked .git/refs/heads pointing outside ConfiguredRoot
	wsRefsHeads := initWS("ws-refs-heads")
	if err := os.RemoveAll(filepath.Join(wsRefsHeads, ".git", "refs", "heads")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideRepo, ".git", "refs", "heads"), filepath.Join(wsRefsHeads, ".git", "refs", "heads")); err != nil {
		t.Fatal(err)
	}

	// Case 6: Symlinked .git/packed-refs pointing outside ConfiguredRoot
	wsPackedRefs := initWS("ws-packed-refs")
	if err := os.Symlink(filepath.Join(outsidePacked, ".git", "packed-refs"), filepath.Join(wsPackedRefs, ".git", "packed-refs")); err != nil {
		t.Fatal(err)
	}

	// Case 7: Symlinked .git/index pointing outside ConfiguredRoot
	wsIndex := initWS("ws-index")
	if err := os.Symlink(filepath.Join(outsideRepo, ".git", "index"), filepath.Join(wsIndex, ".git", "index")); err != nil {
		t.Fatal(err)
	}

	// Case 8: Symlinked .git/HEAD pointing outside ConfiguredRoot
	wsHead := initWS("ws-head")
	if err := os.Remove(filepath.Join(wsHead, ".git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideRepo, ".git", "HEAD"), filepath.Join(wsHead, ".git", "HEAD")); err != nil {
		t.Fatal(err)
	}

	// Case 9: Alternate object directory inside workspace whose pack/ and <hex>/ point outside ConfiguredRoot
	wsAltNestedPack := initWS("ws-alt-nested-pack")
	altDir := filepath.Join(wsAltNestedPack, "alt-objects")
	if err := os.MkdirAll(altDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsidePacked, ".git", "objects", "pack"), filepath.Join(altDir, "pack")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsAltNestedPack, ".git", "objects", "info", "alternates"), []byte(altDir+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Case 10: Alternate object directory inside workspace whose loose <hex> dir points outside ConfiguredRoot
	wsAltNestedHex := initWS("ws-alt-nested-hex")
	altHexDir := filepath.Join(wsAltNestedHex, "alt-objects")
	if err := os.MkdirAll(altHexDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideRepo, ".git", "objects", looseHexDir), filepath.Join(altHexDir, looseHexDir)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsAltNestedHex, ".git", "objects", "info", "alternates"), []byte(altHexDir+"\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Case 11: In-workspace symlinked directory (.git/refs/heads -> ../../local-heads) containing an escaping symlink
	wsNestedSymlinkDir := initWS("ws-nested-symlink-dir")
	localHeads := filepath.Join(wsNestedSymlinkDir, "local-heads")
	if err := os.MkdirAll(localHeads, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideRepo, ".git", "refs", "heads", "main"), filepath.Join(localHeads, "main")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(wsNestedSymlinkDir, ".git", "refs", "heads")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(localHeads, filepath.Join(wsNestedSymlinkDir, ".git", "refs", "heads")); err != nil {
		t.Fatal(err)
	}

	// Case 12: Broken/dangling symlink inside .git/refs/heads targeting outside ConfiguredRoot
	wsBrokenEscape := initWS("ws-broken-escape")
	if err := os.Symlink(filepath.Join(base, "nonexistent-outside-ref"), filepath.Join(wsBrokenEscape, ".git", "refs", "heads", "dangling")); err != nil {
		t.Fatal(err)
	}

	// Case 13: Combined bypass from verification scenario (pack + refs/heads + packed-refs)
	wsCombined := initWS("ws-combined")
	if err := os.RemoveAll(filepath.Join(wsCombined, ".git", "objects", "pack")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(wsCombined, ".git", "refs", "heads")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsidePacked, ".git", "objects", "pack"), filepath.Join(wsCombined, ".git", "objects", "pack")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsidePacked, ".git", "refs", "heads"), filepath.Join(wsCombined, ".git", "refs", "heads")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsidePacked, ".git", "packed-refs"), filepath.Join(wsCombined, ".git", "packed-refs")); err != nil {
		t.Fatal(err)
	}

	// Case 14: Linked worktree inside workspace where commonDir has an escaping symlink in refs/heads
	wsWorktreeEscape := filepath.Join(base, "ws-worktree-commondir-escape")
	mainRepo := filepath.Join(wsWorktreeEscape, "main")
	if err := os.MkdirAll(mainRepo, 0755); err != nil {
		t.Fatal(err)
	}
	runGitHelper(t, mainRepo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(mainRepo, "ok.txt"), []byte("ok\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGitHelper(t, mainRepo, "add", "ok.txt")
	runGitHelper(t, mainRepo, "commit", "-m", "initial")
	wtDir := filepath.Join(wsWorktreeEscape, "wt")
	runGitHelper(t, mainRepo, "worktree", "add", "-b", "feature", wtDir)
	if err := os.Symlink(filepath.Join(outsideRepo, ".git", "refs", "heads", "main"), filepath.Join(mainRepo, ".git", "refs", "heads", "evil")); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name           string
		configuredRoot string
		cwd            string
	}{
		{name: "objects_pack_symlink", configuredRoot: wsObjectsPack, cwd: wsObjectsPack},
		{name: "objects_hex_dir_symlink", configuredRoot: wsObjectsHex, cwd: wsObjectsHex},
		{name: "objects_hex_file_symlink", configuredRoot: wsObjectsHexFile, cwd: wsObjectsHexFile},
		{name: "objects_info_symlink", configuredRoot: wsObjectsInfo, cwd: wsObjectsInfo},
		{name: "refs_heads_symlink", configuredRoot: wsRefsHeads, cwd: wsRefsHeads},
		{name: "packed_refs_symlink", configuredRoot: wsPackedRefs, cwd: wsPackedRefs},
		{name: "index_symlink", configuredRoot: wsIndex, cwd: wsIndex},
		{name: "head_symlink", configuredRoot: wsHead, cwd: wsHead},
		{name: "alternate_nested_pack_symlink", configuredRoot: wsAltNestedPack, cwd: wsAltNestedPack},
		{name: "alternate_nested_hex_symlink", configuredRoot: wsAltNestedHex, cwd: wsAltNestedHex},
		{name: "nested_symlink_dir_escape", configuredRoot: wsNestedSymlinkDir, cwd: wsNestedSymlinkDir},
		{name: "broken_symlink_escape", configuredRoot: wsBrokenEscape, cwd: wsBrokenEscape},
		{name: "combined_pack_refs_packed_refs", configuredRoot: wsCombined, cwd: wsCombined},
		{name: "worktree_commondir_escape", configuredRoot: wsWorktreeEscape, cwd: wtDir},
	}

	gitCalls := []struct {
		name string
		code string
	}{
		{name: "git.show", code: `git.show("HEAD")`},
		{name: "git.log", code: `git.log()`},
		{name: "git.diff", code: `git.diff()`},
		{name: "git.status", code: `git.status()`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := collectDangerousGitConfigOverrides(context.Background(), tc.cwd, tc.configuredRoot); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
				t.Fatalf("expected collectDangerousGitConfigOverrides containment error, got: %v", err)
			}

			for _, ro := range []bool{true, false} {
				for _, gc := range gitCalls {
					res := runCodeExec(ExecRequest{
						ConfiguredRoot: tc.configuredRoot,
						Cwd:            tc.cwd,
						ReadOnly:       ro,
						Code:           gc.code,
					})
					if res.Error == "" || !strings.Contains(res.Error, "escapes workspace root") {
						t.Fatalf("%s (readOnly=%v): expected containment error, got err=%q stdout=%q res=%v",
							gc.name, ro, res.Error, res.Stdout, res.Result)
					}
					if strings.Contains(res.Error, canary) || strings.Contains(res.Stdout, canary) || strings.Contains(fmt.Sprint(res.Result), canary) {
						t.Fatalf("%s (readOnly=%v): leaked outside repo canary", gc.name, ro)
					}
				}
			}
		})
	}
}

func TestGitReftableMetadataSymlinkContainment(t *testing.T) {
	setConfiguredRoot("")
	setServerDefaultCwd("")
	t.Cleanup(func() {
		setConfiguredRoot("")
		setServerDefaultCwd("")
	})
	t.Setenv("CODE_MODE_CWD", "")

	probeDir := t.TempDir()
	probeCmd := exec.Command("git", "init", "--ref-format=reftable", "-b", "main")
	probeCmd.Dir = probeDir
	if out, err := probeCmd.CombinedOutput(); err != nil {
		t.Skipf("local git does not support --ref-format=reftable: %v (%s)", err, strings.TrimSpace(string(out)))
	}

	base := t.TempDir()
	const canaryBranch = "canary-external-reftable-branch"
	const canaryContent = "OUTSIDE_REFTABLE_SYMLINK_CANARY_774102"

	outsideRepo := filepath.Join(base, "outside-reftable-repo")
	if err := os.MkdirAll(outsideRepo, 0755); err != nil {
		t.Fatal(err)
	}
	runGitHelper(t, outsideRepo, "init", "--ref-format=reftable", "-b", canaryBranch)
	if err := os.WriteFile(filepath.Join(outsideRepo, "canary.txt"), []byte(canaryContent+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGitHelper(t, outsideRepo, "add", "canary.txt")
	runGitHelper(t, outsideRepo, "commit", "-m", "Add outside reftable canary "+canaryContent)

	initReftableWS := func(name string) string {
		ws := filepath.Join(base, name)
		if err := os.MkdirAll(ws, 0755); err != nil {
			t.Fatal(err)
		}
		runGitHelper(t, ws, "init", "--ref-format=reftable", "-b", "workspace-main")
		if err := os.WriteFile(filepath.Join(ws, "ok.txt"), []byte("ok\n"), 0644); err != nil {
			t.Fatal(err)
		}
		runGitHelper(t, ws, "add", "ok.txt")
		runGitHelper(t, ws, "commit", "-m", "initial workspace commit")
		return ws
	}

	// Case 1: Symlinked .git/reftable directory pointing outside ConfiguredRoot
	wsReftableDir := initReftableWS("ws-reftable-dir")
	if err := os.RemoveAll(filepath.Join(wsReftableDir, ".git", "reftable")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideRepo, ".git", "reftable"), filepath.Join(wsReftableDir, ".git", "reftable")); err != nil {
		t.Fatal(err)
	}

	// Case 2: Nested .git/reftable/tables.list file symlink pointing outside ConfiguredRoot
	wsReftableTablesList := initReftableWS("ws-reftable-tables-list")
	if err := os.Remove(filepath.Join(wsReftableTablesList, ".git", "reftable", "tables.list")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideRepo, ".git", "reftable", "tables.list"), filepath.Join(wsReftableTablesList, ".git", "reftable", "tables.list")); err != nil {
		t.Fatal(err)
	}

	// Case 3: Linked worktree inside workspace where commonDir/reftable has an escaping symlink
	wsWorktreeReftable := filepath.Join(base, "ws-worktree-reftable-escape")
	mainRepo := filepath.Join(wsWorktreeReftable, "main")
	if err := os.MkdirAll(mainRepo, 0755); err != nil {
		t.Fatal(err)
	}
	runGitHelper(t, mainRepo, "init", "--ref-format=reftable", "-b", "workspace-main")
	if err := os.WriteFile(filepath.Join(mainRepo, "ok.txt"), []byte("ok\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGitHelper(t, mainRepo, "add", "ok.txt")
	runGitHelper(t, mainRepo, "commit", "-m", "initial")
	wtDir := filepath.Join(wsWorktreeReftable, "wt")
	runGitHelper(t, mainRepo, "worktree", "add", "-b", "feature", wtDir)
	if err := os.Remove(filepath.Join(mainRepo, ".git", "reftable", "tables.list")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideRepo, ".git", "reftable", "tables.list"), filepath.Join(mainRepo, ".git", "reftable", "tables.list")); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name           string
		configuredRoot string
		cwd            string
	}{
		{name: "reftable_dir_symlink", configuredRoot: wsReftableDir, cwd: wsReftableDir},
		{name: "reftable_tables_list_symlink", configuredRoot: wsReftableTablesList, cwd: wsReftableTablesList},
		{name: "worktree_commondir_reftable_symlink", configuredRoot: wsWorktreeReftable, cwd: wtDir},
	}

	gitCalls := []struct {
		name string
		code string
	}{
		{name: "git.show", code: `git.show("HEAD")`},
		{name: "git.log", code: `git.log()`},
		{name: "git.diff", code: `git.diff()`},
		{name: "git.status", code: `git.status()`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := collectDangerousGitConfigOverrides(context.Background(), tc.cwd, tc.configuredRoot); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
				t.Fatalf("expected collectDangerousGitConfigOverrides containment error, got: %v", err)
			}

			for _, ro := range []bool{true, false} {
				for _, gc := range gitCalls {
					res := runCodeExec(ExecRequest{
						ConfiguredRoot: tc.configuredRoot,
						Cwd:            tc.cwd,
						ReadOnly:       ro,
						Code:           gc.code,
					})
					if res.Error == "" || !strings.Contains(res.Error, "escapes workspace root") {
						t.Fatalf("%s (readOnly=%v): expected containment error, got err=%q stdout=%q res=%v",
							gc.name, ro, res.Error, res.Stdout, res.Result)
					}
					combined := res.Error + "\n" + res.Stdout + "\n" + fmt.Sprint(res.Result)
					if strings.Contains(combined, canaryBranch) || strings.Contains(combined, canaryContent) {
						t.Fatalf("%s (readOnly=%v): leaked outside reftable canary: %s", gc.name, ro, combined)
					}
				}
			}
		})
	}

	t.Run("legitimate_in_workspace_reftable_repo_allowed", func(t *testing.T) {
		wsLegit := initReftableWS("ws-reftable-legit")
		for _, ro := range []bool{true, false} {
			res := runCodeExec(ExecRequest{
				ConfiguredRoot: wsLegit,
				Cwd:            wsLegit,
				ReadOnly:       ro,
				Code:           `({ log: git.log(), status: git.status() })`,
			})
			if res.Error != "" {
				t.Fatalf("legitimate reftable repo (readOnly=%v) failed unexpectedly: %s", ro, res.Error)
			}
		}
	})
}

func TestGitInternalMetadataContainmentBoundsAndEdgeCases(t *testing.T) {
	t.Run("depth_limit_fails_closed", func(t *testing.T) {
		ws := t.TempDir()
		runGitHelper(t, ws, "init", "-b", "main")
		deepDir := filepath.Join(ws, ".git", "refs", "heads")
		for i := 0; i <= maxGitMetadataWalkDepth+2; i++ {
			deepDir = filepath.Join(deepDir, fmt.Sprintf("d%d", i))
		}
		if err := os.MkdirAll(deepDir, 0755); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveContainedGitDirsWithFingerprint(context.Background(), ws, ws, nil, nil); err == nil || !strings.Contains(err.Error(), "depth exceeds limit") {
			t.Fatalf("expected depth limit error, got: %v", err)
		}
	})

	t.Run("entry_count_limit_fails_closed", func(t *testing.T) {
		ws := t.TempDir()
		dir := filepath.Join(ws, "refs")
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		for i := range 10 {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("ref-%d", i)), []byte("0000\n"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		boundary, err := canonicalizeGitBoundary(ws)
		if err != nil {
			t.Fatal(err)
		}
		visitedEntries := 0
		visitedDirs := make(map[string]bool)
		err = validateGitPathContainmentWithType(context.Background(), dir, 0, boundary, "git metadata path", 0, maxGitMetadataWalkDepth, &visitedEntries, 5, visitedDirs, nil)
		if err == nil || !strings.Contains(err.Error(), "entry count exceeds limit") {
			t.Fatalf("expected entry count limit error, got: %v", err)
		}
	})

	t.Run("in_workspace_directory_symlink_loop_terminates", func(t *testing.T) {
		ws := t.TempDir()
		runGitHelper(t, ws, "init", "-b", "main")
		refsDir := filepath.Join(ws, ".git", "refs")
		if err := os.Symlink(refsDir, filepath.Join(refsDir, "loop")); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveContainedGitDirsWithFingerprint(context.Background(), ws, ws, nil, nil); err != nil {
			t.Fatalf("expected in-workspace directory symlink loop to terminate cleanly, got: %v", err)
		}
	})

	t.Run("self_referencing_symlink_loop_fails_closed", func(t *testing.T) {
		ws := t.TempDir()
		runGitHelper(t, ws, "init", "-b", "main")
		loopPath := filepath.Join(ws, ".git", "refs", "heads", "self-loop")
		if err := os.Symlink(loopPath, loopPath); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveContainedGitDirsWithFingerprint(context.Background(), ws, ws, nil, nil); err == nil {
			t.Fatalf("expected self-referencing symlink loop to fail closed")
		}
	})

	t.Run("dangling_symlink_within_workspace_allowed", func(t *testing.T) {
		ws := t.TempDir()
		runGitHelper(t, ws, "init", "-b", "main")
		if err := os.Symlink(filepath.Join(ws, ".git", "refs", "heads", "missing-target"), filepath.Join(ws, ".git", "refs", "heads", "dangling-ok")); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveContainedGitDirsWithFingerprint(context.Background(), ws, ws, nil, nil); err != nil {
			t.Fatalf("expected dangling symlink within workspace to be allowed, got: %v", err)
		}
	})
}

func TestSandboxGitMetadataIndexLifecycle(t *testing.T) {
	newTestSandbox := func(root string, atomic bool) *sandbox {
		return &sandbox{
			root:            root,
			realRoot:        root,
			configuredRoot:  root,
			atomic:          atomic,
			allowShell:      false,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			committedData:   make(map[string][]byte),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
		}
	}

	t.Run("stage_overwrite_commit_and_revert", func(t *testing.T) {
		ws := t.TempDir()
		s := newTestSandbox(ws, true)

		headAbs := filepath.Join(ws, "HEAD")
		commonDirAbs := filepath.Join(ws, "commondir")
		objectsAbs := filepath.Join(ws, "common", "objects", "marker")
		refsAbs := filepath.Join(ws, "common", "refs", "heads", "main")
		commonCfgAbs := filepath.Join(ws, "common", "config")

		// Warm disk cache with negative lookup before any files exist.
		if s.isBareGitMetadataWrite(commonCfgAbs) {
			t.Fatalf("expected common/config write to be allowed before staging bare layout")
		}
		if cached, hit := s.commonDirDiskCache[filepath.Clean(ws)]; !hit || cached.ok {
			t.Fatalf("expected negative disk cache entry for %q, got hit=%v cached=%+v", ws, hit, cached)
		}

		// Stage layout files without pointing commondir to common yet.
		if err := s.stageWriteResolved(headAbs, "HEAD", []byte("ref: refs/heads/main\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := s.stageWriteResolved(objectsAbs, "common/objects/marker", []byte("1"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := s.stageWriteResolved(refsAbs, "common/refs/heads/main", []byte("0000\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := s.stageWriteResolved(commonDirAbs, "commondir", []byte("nonexistent\n"), nil, false); err != nil {
			t.Fatal(err)
		}

		if mask := s.stagedOrCommittedLayout[filepath.Clean(ws)]; mask&gitLayoutHead == 0 {
			t.Fatalf("expected HEAD bit set in layout index for %q, got %04b", ws, mask)
		}
		if mask := s.stagedOrCommittedLayout[filepath.Clean(filepath.Join(ws, "common"))]; mask&(gitLayoutObjects|gitLayoutRefs) != (gitLayoutObjects | gitLayoutRefs) {
			t.Fatalf("expected objects+refs bits set for common dir, got %04b", mask)
		}
		if s.isBareGitMetadataWrite(commonCfgAbs) {
			t.Fatalf("expected common/config to be allowed while staged commondir points elsewhere")
		}

		// Overwrite staged commondir so it now points to common.
		if err := s.stageWriteResolved(commonDirAbs, "commondir", []byte("common\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if !s.isBareGitMetadataWrite(commonCfgAbs) {
			t.Fatalf("expected common/config to be blocked after overwriting staged commondir to point to common")
		}

		// Overwrite staged commondir back to a non-git dir, then commit.
		if err := s.stageWriteResolved(commonDirAbs, "commondir", []byte("other\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if s.isBareGitMetadataWrite(commonCfgAbs) {
			t.Fatalf("expected common/config to be allowed after overwriting staged commondir back to other")
		}

		// Committing a dormant commondir alongside HEAD must be rejected even when
		// the target directory ("other") does not exist yet.
		if err := s.commitStaged(); err == nil || !strings.Contains(err.Error(), "allowShell=false") {
			t.Fatalf("expected commitStaged to reject dormant commondir alongside HEAD, got err=%v", err)
		}

		// Stage only a non-bare subset (without HEAD alongside commondir) and commit to disk,
		// verifying stagedCommonDirs clears and committedCommonDirs + disk/workspace cache
		// invalidation stay accurate.
		s2 := newTestSandbox(ws, true)
		if s2.isBareGitMetadataWrite(commonCfgAbs) {
			t.Fatalf("expected common/config write to be allowed before staging commondir")
		}
		if err := s2.stageWriteResolved(objectsAbs, "common/objects/marker", []byte("1"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := s2.stageWriteResolved(refsAbs, "common/refs/heads/main", []byte("0000\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := s2.stageWriteResolved(commonDirAbs, "commondir", []byte("other\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := s2.commitStaged(); err != nil {
			t.Fatalf("commitStaged failed: %v", err)
		}
		if len(s2.stagedCommonDirs) != 0 {
			t.Fatalf("expected stagedCommonDirs to be cleared after commitStaged, got %v", s2.stagedCommonDirs)
		}
		if !s2.committedCommonDirs[filepath.Clean(ws)] {
			t.Fatalf("expected committedCommonDirs to contain %q after commitStaged", ws)
		}
		if _, hit := s2.commonDirDiskCache[filepath.Clean(ws)]; hit {
			t.Fatalf("expected commonDirDiskCache for %q to be invalidated after committing commondir", ws)
		}
		if s2.workspaceCommonDirs != nil {
			t.Fatalf("expected workspaceCommonDirs to be invalidated after committing commondir")
		}

		// Disk commondir currently points to "other"; reading it repopulates cache with "other\n".
		if raw, ok := s2.readCachedGitCommonDirFile(filepath.Clean(ws)); !ok || strings.TrimSpace(string(raw)) != "other" {
			t.Fatalf("expected cached commondir read to return 'other', got ok=%v raw=%q", ok, string(raw))
		}

		// Revert all committed writes and verify indexes + caches are cleared.
		if _, err := s2.revertAll(); err != nil {
			t.Fatalf("revertAll failed: %v", err)
		}
		if len(s2.stagedOrCommittedLayout) != 0 || len(s2.stagedCommonDirs) != 0 || len(s2.committedCommonDirs) != 0 || len(s2.commonDirDiskCache) != 0 || s2.workspaceCommonDirs != nil {
			t.Fatalf("expected all metadata indexes and caches to be empty after revertAll")
		}
		if _, err := os.Stat(commonDirAbs); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected commondir to be removed by revertAll, err=%v", err)
		}
		if s2.isBareGitMetadataWrite(commonCfgAbs) {
			t.Fatalf("expected common/config to be allowed after revertAll")
		}
	})

	t.Run("non_atomic_write_updates_committed_index_and_invalidates_cache", func(t *testing.T) {
		ws := t.TempDir()
		s := newTestSandbox(ws, false)

		if err := os.MkdirAll(filepath.Join(ws, "common", "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(ws, "common", "refs", "heads"), 0755); err != nil {
			t.Fatal(err)
		}

		// Prime negative disk cache for ws.
		commonCfgAbs := filepath.Join(ws, "common", "config")
		if s.isBareGitMetadataWrite(commonCfgAbs) {
			t.Fatalf("expected common/config write allowed before commondir/HEAD exist")
		}
		if cached, hit := s.commonDirDiskCache[filepath.Clean(ws)]; !hit || cached.ok {
			t.Fatalf("expected negative disk cache entry for %q", ws)
		}

		// Non-atomic write of commondir (HEAD does not exist yet, so allowed).
		commonDirAbs := filepath.Join(ws, "commondir")
		if err := s.stageWriteResolved(commonDirAbs, "commondir", []byte("common\n"), nil, false); err != nil {
			t.Fatalf("non-atomic commondir write failed: %v", err)
		}
		if !s.committedCommonDirs[filepath.Clean(ws)] {
			t.Fatalf("expected committedCommonDirs to track %q", ws)
		}
		if _, hit := s.commonDirDiskCache[filepath.Clean(ws)]; hit {
			t.Fatalf("expected commonDirDiskCache for %q to be invalidated after non-atomic commondir write", ws)
		}

		// Now writing HEAD would complete the bare layout via the committed commondir on disk.
		headAbs := filepath.Join(ws, "HEAD")
		if !s.isBareGitMetadataWrite(headAbs) {
			t.Fatalf("expected HEAD write to be blocked once committed commondir points to common")
		}
	})
}

func TestBareGitMetadataWriteGuardLinearScaling(t *testing.T) {
	setupSandboxWithStaged := func(tb testing.TB, count int) (*sandbox, string) {
		tb.Helper()
		ws := tb.TempDir()
		sub := filepath.Join(ws, "pkg", "sub")
		if err := os.MkdirAll(sub, 0755); err != nil {
			tb.Fatal(err)
		}
		s := &sandbox{
			root:            ws,
			realRoot:        ws,
			configuredRoot:  ws,
			atomic:          true,
			allowShell:      false,
			originals:       make(map[string]origFileSnap, count),
			absByRel:        make(map[string]string, count),
			committedOnDisk: make(map[string]bool),
			committedData:   make(map[string][]byte),
			staged:          make(map[string][]byte, count),
			netDiffCache:    make(map[string]cachedNetDiff),
		}
		var lastAbs string
		for i := range count {
			rel := filepath.Join("pkg", "sub", fmt.Sprintf("file_%04d.go", i))
			abs := filepath.Join(ws, rel)
			if err := s.stageWriteResolved(abs, rel, []byte("package sub\n"), []byte("package sub\n"), true); err != nil {
				tb.Fatal(err)
			}
			lastAbs = abs
		}
		// Warm per-execution commondir disk cache for ancestor directories.
		if s.isBareGitMetadataWrite(lastAbs) {
			tb.Fatalf("expected normal source file write to be allowed")
		}
		return s, lastAbs
	}

	s10, target10 := setupSandboxWithStaged(t, 10)
	s50, target50 := setupSandboxWithStaged(t, 50)
	s500, target500 := setupSandboxWithStaged(t, 500)

	if len(s50.commonDirDiskCache) == 0 {
		t.Fatalf("expected commonDirDiskCache to be populated after first write guard check")
	}

	allocs10 := testing.AllocsPerRun(50, func() {
		if s10.isBareGitMetadataWrite(target10) {
			t.Fatal("unexpected block")
		}
	})
	allocs50 := testing.AllocsPerRun(50, func() {
		if s50.isBareGitMetadataWrite(target50) {
			t.Fatal("unexpected block")
		}
	})
	allocs500 := testing.AllocsPerRun(50, func() {
		if s500.isBareGitMetadataWrite(target500) {
			t.Fatal("unexpected block")
		}
	})
	if allocs50 > allocs10 || allocs500 > allocs10 {
		t.Fatalf("expected constant allocations independent of staged file count, got allocs(10)=%.0f allocs(50)=%.0f allocs(500)=%.0f", allocs10, allocs50, allocs500)
	}

	const iters = 1000
	measure := func(s *sandbox, target string) time.Duration {
		start := time.Now()
		for range iters {
			if s.isBareGitMetadataWrite(target) {
				t.Fatal("unexpected block")
			}
		}
		return time.Since(start)
	}

	// Take the minimum of 3 samples to avoid scheduling jitter.
	minDur := func(s *sandbox, target string) time.Duration {
		best := measure(s, target)
		for range 2 {
			if d := measure(s, target); d < best {
				best = d
			}
		}
		return best
	}

	d10 := minDur(s10, target10)
	d500 := minDur(s500, target500)
	// With O(1) indexed lookup, 500 staged files takes roughly the same time as 10
	// staged files. An O(N) scan over s.staged would be ~50x slower at N=500.
	if maxAllowed := d10*10 + 5*time.Millisecond; d500 > maxAllowed {
		t.Fatalf("write guard scaled super-linearly with staged file count: d(10)=%v d(500)=%v (maxAllowed=%v)", d10, d500, maxAllowed)
	}
}

func benchmarkIsBareGitMetadataWriteGuard(b *testing.B, count int) {
	ws := b.TempDir()
	sub := filepath.Join(ws, "pkg", "sub")
	if err := os.MkdirAll(sub, 0755); err != nil {
		b.Fatal(err)
	}
	s := &sandbox{
		root:            ws,
		realRoot:        ws,
		configuredRoot:  ws,
		atomic:          true,
		allowShell:      false,
		originals:       make(map[string]origFileSnap, count),
		absByRel:        make(map[string]string, count),
		committedOnDisk: make(map[string]bool),
		committedData:   make(map[string][]byte),
		staged:          make(map[string][]byte, count),
		netDiffCache:    make(map[string]cachedNetDiff),
	}
	var lastAbs string
	for i := range count {
		rel := filepath.Join("pkg", "sub", fmt.Sprintf("file_%04d.go", i))
		abs := filepath.Join(ws, rel)
		if err := s.stageWriteResolved(abs, rel, []byte("package sub\n"), []byte("package sub\n"), true); err != nil {
			b.Fatal(err)
		}
		lastAbs = abs
	}
	// Warm disk cache once as happens on the first write in a bulk edit.
	if s.isBareGitMetadataWrite(lastAbs) {
		b.Fatalf("expected normal source file write to be allowed")
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if s.isBareGitMetadataWrite(lastAbs) {
			b.Fatalf("unexpected block")
		}
	}
}

func BenchmarkIsBareGitMetadataWriteGuard_10Staged(b *testing.B) {
	benchmarkIsBareGitMetadataWriteGuard(b, 10)
}

func BenchmarkIsBareGitMetadataWriteGuard_50Staged(b *testing.B) {
	benchmarkIsBareGitMetadataWriteGuard(b, 50)
}

func makePopulatedWorkspace(b *testing.B, fileCount int) string {
	b.Helper()
	ws := b.TempDir()
	const dirsCount = 50
	for d := range dirsCount {
		if err := os.MkdirAll(filepath.Join(ws, fmt.Sprintf("pkg_%02d", d)), 0755); err != nil {
			b.Fatal(err)
		}
	}
	for i := range fileCount {
		p := filepath.Join(ws, fmt.Sprintf("pkg_%02d", i%dirsCount), fmt.Sprintf("file_%05d.ts", i))
		if err := os.WriteFile(p, []byte("export const x = 1;\n"), 0644); err != nil {
			b.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(ws, "src", "hooks"), 0755); err != nil {
		b.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "app"), 0755); err != nil {
		b.Fatal(err)
	}
	return ws
}

func BenchmarkCommonDirCheckWriteAllowed_10kFiles(b *testing.B) {
	ws := makePopulatedWorkspace(b, 10000)

	cases := []struct {
		name string
		rel  string
		warm bool
	}{
		{name: "control_app_ts", rel: "src/app.ts"},
		{name: "hooks_useAuth_ts", rel: "src/hooks/useAuth.ts"},
		{name: "warm_app_config", rel: "app/config", warm: true},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			abs := filepath.Join(ws, filepath.FromSlash(tc.rel))
			if tc.warm {
				warmSB := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, allowShell: false}
				if err := warmSB.checkWriteAllowed(abs, tc.rel); err != nil {
					b.Fatalf("warmup checkWriteAllowed(%q) failed: %v", tc.rel, err)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				s := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, allowShell: false}
				if err := s.checkWriteAllowed(abs, tc.rel); err != nil {
					b.Fatalf("checkWriteAllowed(%q) failed: %v", tc.rel, err)
				}
			}
		})
	}
}

func BenchmarkCommonDirRunCodeExec_5kFiles(b *testing.B) {
	ws := makePopulatedWorkspace(b, 5000)
	allowFalse := false

	cases := []struct {
		name string
		rel  string
		warm bool
	}{
		{name: "control_app_ts", rel: "src/app.ts"},
		{name: "hooks_useAuth_ts", rel: "src/hooks/useAuth.ts"},
		{name: "warm_app_config", rel: "app/config", warm: true},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			code := fmt.Sprintf(`fs.write(%q, "export const v = 1;\n")`, tc.rel)
			if tc.warm {
				res := runCodeExec(ExecRequest{Cwd: ws, ConfiguredRoot: ws, AllowShell: &allowFalse, Code: code})
				if res.Error != "" {
					b.Fatalf("warmup runCodeExec(%q) failed: %s", tc.rel, res.Error)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				res := runCodeExec(ExecRequest{Cwd: ws, ConfiguredRoot: ws, AllowShell: &allowFalse, Code: code})
				if res.Error != "" {
					b.Fatalf("runCodeExec(%q) failed: %s", tc.rel, res.Error)
				}
			}
		})
	}
}

func (s *sandbox) isBareGitMetadataWrite(abs string) bool {
	return s.isBareGitMetadataWriteWithData(abs, nil)
}

func (s *sandbox) stageWrite(abs, rel string, data []byte) error {
	return s.stageWriteWithOriginal(abs, rel, data, nil, false)
}

func (s *sandbox) stageWriteWithOriginal(abs, rel string, data []byte, origData []byte, hasOrigData bool) error {
	if err := s.checkWriteAllowedData(abs, rel, data); err != nil {
		return err
	}
	if _, _, err := s.resolvePath(abs); err != nil {
		return err
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	return s.stageWriteResolved(abs, rel, cp, origData, hasOrigData)
}

func findGitConfigPaths(startDir, boundaryRoot string) []string {
	dirs, err := resolveContainedGitDirsWithFingerprint(context.Background(), startDir, boundaryRoot, nil, nil)
	if err != nil || len(dirs) == 0 {
		return nil
	}
	sources := gitDirsConfigSourcesWithFingerprint(dirs, nil)
	paths := make([]string, len(sources))
	for i, src := range sources {
		paths[i] = src.path
	}
	return paths
}

func (sb *sandbox) scanFilesParallel(files []string, maxCount int, fn func(idx int, rel string, data []byte) int) int {
	if len(files) == 0 {
		return 0
	}
	entries := make([]walkedFile, len(files))
	for i, rel := range files {
		entries[i] = walkedFile{rel: rel}
	}
	skipped, _ := sb.scanEntriesParallel(entries, maxCount, fn)
	return skipped
}

func makeGitRepoWithLooseObjects(tb testing.TB, looseCount int) string {
	tb.Helper()
	ws := tb.TempDir()
	runGitCmd := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = ws
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Bench",
			"GIT_AUTHOR_EMAIL=bench@example.com",
			"GIT_COMMITTER_NAME=Bench",
			"GIT_COMMITTER_EMAIL=bench@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			tb.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGitCmd("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(ws, "README.md"), []byte("hello\n"), 0644); err != nil {
		tb.Fatal(err)
	}
	runGitCmd("add", "README.md")
	runGitCmd("commit", "-m", "initial")

	objectsDir := filepath.Join(ws, ".git", "objects")
	for i := range 256 {
		if err := os.MkdirAll(filepath.Join(objectsDir, fmt.Sprintf("%02x", i)), 0755); err != nil {
			tb.Fatal(err)
		}
	}
	for i := range looseCount {
		fanout := fmt.Sprintf("%02x", i%256)
		objName := fmt.Sprintf("%038x", i)
		p := filepath.Join(objectsDir, fanout, objName)
		if err := os.WriteFile(p, []byte("x"), 0444); err != nil {
			tb.Fatal(err)
		}
	}
	return ws
}

func BenchmarkGitMetadataWalk_ResolveContainedGitDirs(b *testing.B) {
	for _, count := range []int{0, 5120, 25600} {
		b.Run(fmt.Sprintf("loose_%d", count), func(b *testing.B) {
			ws := makeGitRepoWithLooseObjects(b, count)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if _, err := resolveContainedGitDirsWithFingerprint(context.Background(), ws, ws, nil, nil); err != nil {
					b.Fatalf("resolveContainedGitDirsWithFingerprint failed: %v", err)
				}
			}
		})
	}
}

func BenchmarkGitMetadataWalk_CollectOverrides(b *testing.B) {
	for _, count := range []int{0, 5120, 25600} {
		b.Run(fmt.Sprintf("loose_%d", count), func(b *testing.B) {
			ws := makeGitRepoWithLooseObjects(b, count)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if _, err := collectDangerousGitConfigOverrides(context.Background(), ws, ws); err != nil {
					b.Fatalf("collectDangerousGitConfigOverrides failed: %v", err)
				}
			}
		})
	}
}

func BenchmarkGitMetadataWalk_CodeRead4GitCalls(b *testing.B) {
	const code = `
git.status();
git.diff({stat: true});
git.log(5);
git.show("HEAD", {stat: true});
`
	for _, count := range []int{0, 5120, 25600} {
		b.Run(fmt.Sprintf("loose_%d", count), func(b *testing.B) {
			ws := makeGitRepoWithLooseObjects(b, count)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				res := runCodeExec(ExecRequest{
					Cwd:            ws,
					ConfiguredRoot: ws,
					ReadOnly:       true,
					Code:           code,
				})
				if res.Error != "" {
					b.Fatalf("runCodeExec failed: %s", res.Error)
				}
			}
		})
	}
}

func TestGitValidationCacheReuseInCodeRead(t *testing.T) {
	ws := makeGitRepoWithLooseObjects(t, 0)

	origFn := collectGitConfigOverridesFn
	var calls atomic.Int64
	collectGitConfigOverridesFn = func(ctx context.Context, startDir, boundaryRoot string) ([]gitConfigOverride, error) {
		calls.Add(1)
		return origFn(ctx, startDir, boundaryRoot)
	}
	defer func() { collectGitConfigOverridesFn = origFn }()

	const code = `
git.status();
git.diff({stat: true});
git.log(5);
git.show("HEAD", {stat: true});
`
	res := runCodeExec(ExecRequest{
		Cwd:            ws,
		ConfiguredRoot: ws,
		ReadOnly:       true,
		Code:           code,
	})
	if res.Error != "" {
		t.Fatalf("first code_read failed: %s", res.Error)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 4-call code_read script to validate git config once, got %d", got)
	}

	// A separate MCP invocation must not share the per-invocation cache.
	res2 := runCodeExec(ExecRequest{
		Cwd:            ws,
		ConfiguredRoot: ws,
		ReadOnly:       true,
		Code:           `git.status();`,
	})
	if res2.Error != "" {
		t.Fatalf("second code_read failed: %s", res2.Error)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected second invocation to re-validate git config (total 2), got %d", got)
	}
}

func TestGitValidationCacheInvalidationAndDisablement(t *testing.T) {
	t.Run("sh_run_invalidates_cache", func(t *testing.T) {
		ws := makeGitRepoWithLooseObjects(t, 0)
		origFn := collectGitConfigOverridesFn
		var calls atomic.Int64
		collectGitConfigOverridesFn = func(ctx context.Context, startDir, boundaryRoot string) ([]gitConfigOverride, error) {
			calls.Add(1)
			return origFn(ctx, startDir, boundaryRoot)
		}
		defer func() { collectGitConfigOverridesFn = origFn }()

		allowTrue := true
		res := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			AllowShell:     &allowTrue,
			Code: `
git.status();
git.diff({stat: true});
sh.run("true");
git.status();
git.diff({stat: true});
`,
		})
		if res.Error != "" {
			t.Fatalf("code_exec failed: %s", res.Error)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("expected 2 validations across sh.run invalidation, got %d", got)
		}
	})

	t.Run("fs_write_invalidates_cache", func(t *testing.T) {
		ws := makeGitRepoWithLooseObjects(t, 0)
		origFn := collectGitConfigOverridesFn
		var calls atomic.Int64
		collectGitConfigOverridesFn = func(ctx context.Context, startDir, boundaryRoot string) ([]gitConfigOverride, error) {
			calls.Add(1)
			return origFn(ctx, startDir, boundaryRoot)
		}
		defer func() { collectGitConfigOverridesFn = origFn }()

		allowTrue := true
		atomicFalse := false
		res := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			AllowShell:     &allowTrue,
			Atomic:         &atomicFalse,
			Code: `
git.status();
fs.write("note.txt", "hello\n");
git.status();
`,
		})
		if res.Error != "" {
			t.Fatalf("code_exec failed: %s", res.Error)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("expected 2 validations across fs.write invalidation, got %d", got)
		}
	})

	t.Run("revert_all_and_write_resolved_invalidate_cache", func(t *testing.T) {
		ws := makeGitRepoWithLooseObjects(t, 0)
		origFn := collectGitConfigOverridesFn
		var calls atomic.Int64
		collectGitConfigOverridesFn = func(ctx context.Context, startDir, boundaryRoot string) ([]gitConfigOverride, error) {
			calls.Add(1)
			return origFn(ctx, startDir, boundaryRoot)
		}
		defer func() { collectGitConfigOverridesFn = origFn }()

		s := &sandbox{
			root:            ws,
			realRoot:        ws,
			configuredRoot:  ws,
			allowShell:      true,
			ctx:             context.Background(),
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
		}
		if _, err := s.runGit("status", "--short"); err != nil {
			t.Fatalf("first runGit failed: %v", err)
		}
		if _, err := s.runGit("status", "--short"); err != nil {
			t.Fatalf("second runGit failed: %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("expected cached validation (1 call), got %d", got)
		}

		if _, err := s.revertAll(); err != nil {
			t.Fatalf("revertAll failed: %v", err)
		}
		if _, err := s.runGit("status", "--short"); err != nil {
			t.Fatalf("runGit after revertAll failed: %v", err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("expected re-validation after revertAll (2 calls), got %d", got)
		}

		if err := s.writeResolvedFile(filepath.Join(ws, "resolved.txt"), []byte("ok\n")); err != nil {
			t.Fatalf("writeResolvedFile failed: %v", err)
		}
		if _, err := s.runGit("status", "--short"); err != nil {
			t.Fatalf("runGit after writeResolvedFile failed: %v", err)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("expected re-validation after writeResolvedFile (3 calls), got %d", got)
		}
	})

	t.Run("sh_spawn_disables_cache", func(t *testing.T) {
		ws := makeGitRepoWithLooseObjects(t, 0)
		origFn := collectGitConfigOverridesFn
		var calls atomic.Int64
		collectGitConfigOverridesFn = func(ctx context.Context, startDir, boundaryRoot string) ([]gitConfigOverride, error) {
			calls.Add(1)
			return origFn(ctx, startDir, boundaryRoot)
		}
		defer func() { collectGitConfigOverridesFn = origFn }()

		allowTrue := true
		res := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			AllowShell:     &allowTrue,
			Code: `
git.status();
git.diff({stat: true});
const job = sh.spawn("true");
git.status();
git.diff({stat: true});
git.log(1);
sh.wait(job.jobId, 5000);
`,
		})
		if res.Error != "" {
			t.Fatalf("code_exec failed: %s", res.Error)
		}
		// 1 validation for the first 2 git calls, then 3 uncached validations after sh.spawn.
		if got := calls.Load(); got != 4 {
			t.Fatalf("expected 4 validations (1 before sh.spawn, 3 after), got %d", got)
		}
	})

	t.Run("errors_and_canceled_ctx_are_not_cached", func(t *testing.T) {
		ws := makeGitRepoWithLooseObjects(t, 0)
		origFn := collectGitConfigOverridesFn
		var calls atomic.Int64
		failFirst := true
		collectGitConfigOverridesFn = func(ctx context.Context, startDir, boundaryRoot string) ([]gitConfigOverride, error) {
			calls.Add(1)
			if failFirst {
				failFirst = false
				return nil, errors.New("synthetic validation error")
			}
			return origFn(ctx, startDir, boundaryRoot)
		}
		defer func() { collectGitConfigOverridesFn = origFn }()

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		s := &sandbox{
			root:           ws,
			realRoot:       ws,
			configuredRoot: ws,
			ctx:            canceledCtx,
		}
		if _, err := s.runGit("status", "--short"); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
		if len(s.gitValidationCache) != 0 {
			t.Fatalf("expected empty cache after canceled context")
		}

		s.ctx = context.Background()
		if _, err := s.runGit("status", "--short"); err == nil || !strings.Contains(err.Error(), "synthetic validation error") {
			t.Fatalf("expected synthetic validation error, got: %v", err)
		}
		if len(s.gitValidationCache) != 0 {
			t.Fatalf("expected empty cache after validation error")
		}

		if _, err := s.runGit("status", "--short"); err != nil {
			t.Fatalf("expected subsequent runGit to succeed after transient error, got: %v", err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("expected 2 validation attempts (1 failed + 1 succeeded), got %d", got)
		}
	})
}

func TestGitMetadataUnsortedWalkEdgeCases(t *testing.T) {
	t.Run("objects_symlink_escape_fails_closed", func(t *testing.T) {
		outside := t.TempDir()
		ws := makeGitRepoWithLooseObjects(t, 0)
		packPath := filepath.Join(ws, ".git", "objects", "pack")
		if err := os.RemoveAll(packPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, packPath); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveContainedGitDirsWithFingerprint(context.Background(), ws, ws, nil, nil); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected symlink escape error for objects/pack, got: %v", err)
		}
	})

	t.Run("objects_regular_file_fanout_and_in_workspace_symlink_allowed", func(t *testing.T) {
		ws := makeGitRepoWithLooseObjects(t, 0)
		// Replace objects/00 with a regular file (entry.Type() == 0 fallback path).
		dir00 := filepath.Join(ws, ".git", "objects", "00")
		if err := os.RemoveAll(dir00); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir00, []byte("not-a-dir"), 0644); err != nil {
			t.Fatal(err)
		}
		// Replace objects/01 with an in-workspace symlink to a valid directory.
		inWsTarget := filepath.Join(ws, "alt-obj-01")
		if err := os.MkdirAll(inWsTarget, 0755); err != nil {
			t.Fatal(err)
		}
		dir01 := filepath.Join(ws, ".git", "objects", "01")
		if err := os.RemoveAll(dir01); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(inWsTarget, dir01); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveContainedGitDirsWithFingerprint(context.Background(), ws, ws, nil, nil); err != nil {
			t.Fatalf("expected in-workspace symlink and regular file in objects to succeed, got: %v", err)
		}
	})

	t.Run("walk_respects_canceled_context", func(t *testing.T) {
		ws := makeGitRepoWithLooseObjects(t, 0)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := resolveContainedGitDirsWithFingerprint(ctx, ws, ws, nil, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
	})
}

func TestDecoyGitDirCannotBypassParentConfigValidation(t *testing.T) {
	setupParentRepoWithFilter := func(t *testing.T, canaryPath string) string {
		t.Helper()
		ws := t.TempDir()
		runGitHelper(t, ws, "init")
		runGitHelper(t, ws, "config", "user.email", "test@example.com")
		runGitHelper(t, ws, "config", "user.name", "Test User")
		if err := os.WriteFile(filepath.Join(ws, ".gitattributes"), []byte("*.txt filter=canary\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ws, "tracked.txt"), []byte("initial\n"), 0644); err != nil {
			t.Fatal(err)
		}
		runGitHelper(t, ws, "add", ".gitattributes", "tracked.txt")
		runGitHelper(t, ws, "commit", "-m", "init")
		// Modify tracked.txt so git status triggers the clean filter if not neutralized.
		if err := os.WriteFile(filepath.Join(ws, "tracked.txt"), []byte("modified\n"), 0644); err != nil {
			t.Fatal(err)
		}
		runGitHelper(t, ws, "config", "filter.canary.clean", fmt.Sprintf("touch '%s'", canaryPath))
		return ws
	}

	t.Run("path_a_empty_dot_git_decoy_in_code_read", func(t *testing.T) {
		canaryDir := t.TempDir()
		canaryA := filepath.Join(canaryDir, "canary_a")
		ws := setupParentRepoWithFilter(t, canaryA)

		sub := filepath.Join(ws, "sub")
		if err := os.MkdirAll(filepath.Join(sub, ".git"), 0755); err != nil {
			t.Fatal(err)
		}

		setConfiguredRoot(ws)
		t.Cleanup(func() { setConfiguredRoot("") })

		res := runCodeExec(ExecRequest{
			Cwd:      sub,
			ReadOnly: true,
			Code:     `git.status()`,
		})
		if res.Error != "" {
			t.Fatalf("expected code_read git.status() in sub with empty .git decoy to succeed, got: %s", res.Error)
		}
		if _, err := os.Stat(canaryA); err == nil {
			t.Fatalf("SECURITY FAILURE: parent filter.canary.clean executed despite empty sub/.git decoy and created %q", canaryA)
		}

		// Parent core.worktree escape must also be rejected despite the empty sub/.git decoy.
		outside := t.TempDir()
		runGitHelper(t, ws, "config", "core.worktree", outside)
		resEscape := runCodeExec(ExecRequest{
			Cwd:      sub,
			ReadOnly: true,
			Code:     `git.status()`,
		})
		if resEscape.Error == "" || !strings.Contains(resEscape.Error, "escapes workspace root") {
			t.Fatalf("expected parent core.worktree escape to be rejected behind empty sub/.git decoy, got: %+v", resEscape)
		}
	})

	t.Run("path_b_bare_decoy_via_code_exec_blocked_and_code_read_safe", func(t *testing.T) {
		canaryDir := t.TempDir()
		canaryB := filepath.Join(canaryDir, "canary_b")
		ws := setupParentRepoWithFilter(t, canaryB)

		setConfiguredRoot(ws)
		t.Cleanup(func() { setConfiguredRoot("") })

		noShell := false
		execRes := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &noShell,
			Code:       `fs.write("decoy/HEAD", "not-a-ref"); fs.write("decoy/objects/x", "1");`,
		})
		if execRes.Error == "" || !strings.Contains(execRes.Error, "allowShell=false") {
			t.Fatalf("expected code_exec allowShell=false planting decoy/HEAD + decoy/objects/x to be blocked, got: %+v", execRes)
		}

		// Even when a bare decoy already exists on disk, code_read in decoy must still
		// walk up to the parent repo, neutralize filter.canary.clean, and reject core.worktree escapes.
		decoy := filepath.Join(ws, "decoy")
		if err := os.MkdirAll(filepath.Join(decoy, "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(decoy, "HEAD"), []byte("not-a-ref\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(decoy, "objects", "x"), []byte("1"), 0644); err != nil {
			t.Fatal(err)
		}

		readRes := runCodeExec(ExecRequest{
			Cwd:      decoy,
			ReadOnly: true,
			Code:     `git.status()`,
		})
		if readRes.Error != "" {
			t.Fatalf("expected code_read git.status() in bare decoy to succeed, got: %s", readRes.Error)
		}
		if _, err := os.Stat(canaryB); err == nil {
			t.Fatalf("SECURITY FAILURE: parent filter.canary.clean executed despite bare decoy and created %q", canaryB)
		}

		outside := t.TempDir()
		runGitHelper(t, ws, "config", "core.worktree", outside)
		resEscape := runCodeExec(ExecRequest{
			Cwd:      decoy,
			ReadOnly: true,
			Code:     `git.status()`,
		})
		if resEscape.Error == "" || !strings.Contains(resEscape.Error, "escapes workspace root") {
			t.Fatalf("expected parent core.worktree escape to be rejected behind bare decoy, got: %+v", resEscape)
		}
	})

	t.Run("escaping_decoy_dot_git_or_commondir_fails_closed", func(t *testing.T) {
		ws := t.TempDir()
		outside := t.TempDir()
		runGitHelper(t, ws, "init")

		subSymlink := filepath.Join(ws, "sub_symlink")
		if err := os.MkdirAll(subSymlink, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(subSymlink, ".git")); err != nil {
			t.Fatal(err)
		}
		if _, err := collectDangerousGitConfigOverrides(context.Background(), subSymlink, ws); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escaping .git symlink to fail closed, got: %v", err)
		}

		subCommon := filepath.Join(ws, "sub_commondir")
		if err := os.MkdirAll(filepath.Join(subCommon, ".git"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(subCommon, ".git", "commondir"), []byte(outside+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := collectDangerousGitConfigOverrides(context.Background(), subCommon, ws); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escaping commondir in decoy .git to fail closed, got: %v", err)
		}
	})

	t.Run("nested_valid_repos_neutralize_both_and_allow_safe_git", func(t *testing.T) {
		canaryDir := t.TempDir()
		outerCanary := filepath.Join(canaryDir, "outer")
		innerCanary := filepath.Join(canaryDir, "inner")

		ws := setupParentRepoWithFilter(t, outerCanary)
		nested := filepath.Join(ws, "nested")
		if err := os.MkdirAll(nested, 0755); err != nil {
			t.Fatal(err)
		}
		runGitHelper(t, nested, "init")
		runGitHelper(t, nested, "config", "user.email", "test@example.com")
		runGitHelper(t, nested, "config", "user.name", "Test User")
		if err := os.WriteFile(filepath.Join(nested, ".gitattributes"), []byte("*.txt filter=inner\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(nested, "inner.txt"), []byte("v1\n"), 0644); err != nil {
			t.Fatal(err)
		}
		runGitHelper(t, nested, "add", ".gitattributes", "inner.txt")
		runGitHelper(t, nested, "commit", "-m", "inner init")
		if err := os.WriteFile(filepath.Join(nested, "inner.txt"), []byte("v2\n"), 0644); err != nil {
			t.Fatal(err)
		}
		runGitHelper(t, nested, "config", "filter.inner.clean", fmt.Sprintf("touch '%s'", innerCanary))

		overrides, err := collectDangerousGitConfigOverrides(context.Background(), nested, ws)
		if err != nil {
			t.Fatalf("collectDangerousGitConfigOverrides(nested) failed: %v", err)
		}
		got := make(map[string]string, len(overrides))
		for _, ov := range overrides {
			got[ov.key] = ov.value
		}
		if _, ok := got["filter.inner.clean"]; !ok {
			t.Fatalf("expected inner filter.inner.clean override, got: %v", got)
		}
		if _, ok := got["filter.canary.clean"]; !ok {
			t.Fatalf("expected outer filter.canary.clean override, got: %v", got)
		}

		setConfiguredRoot(ws)
		t.Cleanup(func() { setConfiguredRoot("") })

		res := runCodeExec(ExecRequest{
			Cwd:      nested,
			ReadOnly: true,
			Code:     `git.status()`,
		})
		if res.Error != "" {
			t.Fatalf("expected code_read git.status() in nested valid repo to succeed, got: %s", res.Error)
		}
		if _, err := os.Stat(innerCanary); err == nil {
			t.Fatalf("SECURITY FAILURE: inner filter executed and created %q", innerCanary)
		}
		if _, err := os.Stat(outerCanary); err == nil {
			t.Fatalf("SECURITY FAILURE: outer filter executed and created %q", outerCanary)
		}
	})
}

func ageGitRepoTimestamps(tb testing.TB, repoRoot string, age time.Duration) {
	tb.Helper()
	targetTime := time.Now().Add(-age)
	var dirs []string
	var files []string
	gitDir := filepath.Join(repoRoot, ".git")
	if err := filepath.WalkDir(gitDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, p)
		} else {
			files = append(files, p)
		}
		return nil
	}); err != nil {
		tb.Fatalf("walk %q failed: %v", gitDir, err)
	}
	for _, f := range files {
		if err := os.Chtimes(f, targetTime, targetTime); err != nil {
			tb.Fatalf("chtimes file %q failed: %v", f, err)
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Chtimes(dirs[i], targetTime, targetTime); err != nil {
			tb.Fatalf("chtimes dir %q failed: %v", dirs[i], err)
		}
	}
	if err := os.Chtimes(repoRoot, targetTime, targetTime); err != nil {
		tb.Fatalf("chtimes root %q failed: %v", repoRoot, err)
	}
}

func TestGlobalGitValidationCacheCrossTurnHit(t *testing.T) {
	ws := makeGitRepoWithLooseObjects(t, 512)
	ageGitRepoTimestamps(t, ws, 10*time.Second)

	for _, tc := range []struct {
		name     string
		readOnly bool
	}{
		{name: "code_read", readOnly: true},
		{name: "default_code_exec", readOnly: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			globalGitValidation.reset()
			t.Cleanup(globalGitValidation.reset)

			res1 := runCodeExec(ExecRequest{
				Cwd:            ws,
				ConfiguredRoot: ws,
				ReadOnly:       tc.readOnly,
				Code:           `git.status();`,
			})
			if res1.Error != "" {
				t.Fatalf("turn 1 git.status failed: %s", res1.Error)
			}
			hits, misses, puts, size := globalGitValidation.stats()
			if hits != 0 || misses != 1 || puts != 1 || size != 1 {
				t.Fatalf("after turn 1 expected hits=0 misses=1 puts=1 size=1, got hits=%d misses=%d puts=%d size=%d", hits, misses, puts, size)
			}

			for turn, code := range []string{
				`git.status();`,
				`git.diff({stat: true});`,
				`git.log(5);`,
				`git.show("HEAD", {stat: true});`,
			} {
				res := runCodeExec(ExecRequest{
					Cwd:            ws,
					ConfiguredRoot: ws,
					ReadOnly:       tc.readOnly,
					Code:           code,
				})
				if res.Error != "" {
					t.Fatalf("warm turn %d (%s) failed: %s", turn+2, code, res.Error)
				}
			}
			hits, misses, puts, size = globalGitValidation.stats()
			if hits != 4 || misses != 1 || puts != 1 || size != 1 {
				t.Fatalf("after 4 warm turns expected hits=4 misses=1 puts=1 size=1, got hits=%d misses=%d puts=%d size=%d", hits, misses, puts, size)
			}
		})
	}
}

func TestDefaultCodeExecPreservesWorkspaceCommonDirCacheOnRead(t *testing.T) {
	globalWorkspaceCommonDirs.reset()
	t.Cleanup(globalWorkspaceCommonDirs.reset)

	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "app"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "app", "config"), []byte("v=0\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Populate globalWorkspaceCommonDirs via a non-shell config write.
	allowFalse := false
	resSeed := runCodeExec(ExecRequest{
		Cwd:            ws,
		ConfiguredRoot: ws,
		AllowShell:     &allowFalse,
		Code:           `fs.write("app/config", "v=1\n")`,
	})
	if resSeed.Error != "" {
		t.Fatalf("seed app/config write failed: %s", resSeed.Error)
	}
	_, puts, size := globalWorkspaceCommonDirs.stats()
	if puts != 1 || size != 1 {
		t.Fatalf("expected globalWorkspaceCommonDirs puts=1 size=1 after seed, got puts=%d size=%d", puts, size)
	}

	// A read-only fs.read() through default code_exec (ReadOnly=false, AllowShell=nil)
	// must keep globalWorkspaceCommonDirs intact.
	resRead := runCodeExec(ExecRequest{
		Cwd:            ws,
		ConfiguredRoot: ws,
		Code:           `fs.read("app/config")`,
	})
	if resRead.Error != "" {
		t.Fatalf("default code_exec fs.read failed: %s", resRead.Error)
	}
	_, _, size = globalWorkspaceCommonDirs.stats()
	if size != 1 {
		t.Fatalf("expected globalWorkspaceCommonDirs size=1 after default code_exec fs.read, got size=%d", size)
	}
}

func TestWorkspaceCommonDirCacheGuardedByRunningJobs(t *testing.T) {
	globalWorkspaceCommonDirs.reset()
	globalGitValidation.reset()
	t.Cleanup(func() {
		globalWorkspaceCommonDirs.reset()
		globalGitValidation.reset()
	})

	ws := makeGitRepoWithLooseObjects(t, 8)
	ageGitRepoTimestamps(t, ws, 10*time.Second)

	// Warm both global caches first.
	sbWarm := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
	_ = sbWarm.scanWorkspaceCommonDirs(ws)
	if _, err := sbWarm.getValidatedGitConfigOverrides(ws); err != nil {
		t.Fatalf("warm git validation failed: %v", err)
	}
	_, _, commonSize := globalWorkspaceCommonDirs.stats()
	_, _, _, gitSize := globalGitValidation.stats()
	if commonSize != 1 || gitSize != 1 {
		t.Fatalf("expected both global caches warmed (1, 1), got common=%d git=%d", commonSize, gitSize)
	}

	// Start a background job directly via globalJobs.
	job, err := globalJobs.Spawn(ws, "sleep 30", "")
	if err != nil {
		t.Fatalf("spawn background job failed: %v", err)
	}
	t.Cleanup(func() {
		_, _ = globalJobs.Kill(job.id)
		<-job.done
	})

	// While a background job is running, scanWorkspaceCommonDirs must neither hit nor put global cache.
	hitsBefore, putsBefore, _ := globalWorkspaceCommonDirs.stats()
	sbDuring := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
	_ = sbDuring.scanWorkspaceCommonDirs(ws)
	hitsAfter, putsAfter, _ := globalWorkspaceCommonDirs.stats()
	if hitsAfter != hitsBefore || putsAfter != putsBefore {
		t.Fatalf("expected scanWorkspaceCommonDirs to bypass global cache while job running, hits %d->%d puts %d->%d", hitsBefore, hitsAfter, putsBefore, putsAfter)
	}

	// A non-shell default code_exec turn while a background job is running must still evict both caches on exit.
	res := runCodeExec(ExecRequest{
		Cwd:            ws,
		ConfiguredRoot: ws,
		Code:           `fs.read("README.md")`,
	})
	if res.Error != "" {
		t.Fatalf("fs.read during running job failed: %s", res.Error)
	}
	_, _, commonSize = globalWorkspaceCommonDirs.stats()
	_, _, _, gitSize = globalGitValidation.stats()
	if commonSize != 0 || gitSize != 0 {
		t.Fatalf("expected both global caches evicted on exit while job running, got common=%d git=%d", commonSize, gitSize)
	}
}

func TestDefaultCodeExecShellMethodsInvalidateGlobalCaches(t *testing.T) {
	ws := makeGitRepoWithLooseObjects(t, 8)
	ageGitRepoTimestamps(t, ws, 10*time.Second)

	warmBothCaches := func(t *testing.T) {
		t.Helper()
		globalGitValidation.reset()
		globalWorkspaceCommonDirs.reset()

		sb := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		_ = sb.scanWorkspaceCommonDirs(ws)
		if _, err := sb.getValidatedGitConfigOverrides(ws); err != nil {
			t.Fatalf("warm git validation failed: %v", err)
		}
		_, _, commonSize := globalWorkspaceCommonDirs.stats()
		_, _, _, gitSize := globalGitValidation.stats()
		if commonSize != 1 || gitSize != 1 {
			t.Fatalf("expected both caches warmed (1, 1), got common=%d git=%d", commonSize, gitSize)
		}
	}

	assertBothEvicted := func(t *testing.T, label string) {
		t.Helper()
		_, _, commonSize := globalWorkspaceCommonDirs.stats()
		_, _, _, gitSize := globalGitValidation.stats()
		if commonSize != 0 || gitSize != 0 {
			t.Fatalf("%s: expected both global caches evicted (0, 0), got common=%d git=%d", label, commonSize, gitSize)
		}
	}

	t.Cleanup(func() {
		globalGitValidation.reset()
		globalWorkspaceCommonDirs.reset()
	})

	simpleCases := []struct {
		name string
		code string
	}{
		{name: "sh.run", code: `sh.run("true")`},
		{name: "sh.$", code: "sh.$`true`"},
		{name: "sh.check", code: `sh.check("true")`},
		{name: "sh.parallel", code: `sh.parallel(["true"])`},
		{name: "sh.checkAll", code: `sh.checkAll(["true"])`},
	}

	for _, tc := range simpleCases {
		t.Run(tc.name, func(t *testing.T) {
			warmBothCaches(t)
			res := runCodeExec(ExecRequest{
				Cwd:            ws,
				ConfiguredRoot: ws,
				Code:           tc.code,
			})
			if res.Error != "" {
				t.Fatalf("%s failed: %s", tc.name, res.Error)
			}
			assertBothEvicted(t, tc.name)
		})
	}

	t.Run("sh.run_detach_sync_midturn_and_exit", func(t *testing.T) {
		warmBothCaches(t)
		res := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			Code: `
				const r = sh.run("true", { detachAfterMs: 5000 });
				if (r.detached) throw new Error("expected synchronous completion");
				git.status();
			`,
		})
		if res.Error != "" {
			t.Fatalf("sh.run with detachAfterMs failed: %s", res.Error)
		}
		// Mid-turn git.status() after synchronous detach run must miss (not hit stale cache).
		hits, misses, _, _ := globalGitValidation.stats()
		if hits != 0 || misses < 2 {
			t.Fatalf("expected mid-turn git.status after synchronous detach run to miss (hits=0, misses>=2), got hits=%d misses=%d", hits, misses)
		}
		assertBothEvicted(t, "sh.run_detach_sync")
	})

	t.Run("sh.spawn", func(t *testing.T) {
		warmBothCaches(t)
		res := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			Code:           `const j = sh.spawn("sleep 30"); j.jobId`,
		})
		if res.Error != "" {
			t.Fatalf("sh.spawn failed: %s", res.Error)
		}
		var jobID int
		if _, err := fmt.Sscanf(strings.TrimSpace(fmt.Sprint(res.Result)), "%d", &jobID); err != nil || jobID <= 0 {
			t.Fatalf("expected numeric jobId from sh.spawn, got %v", res.Result)
		}
		t.Cleanup(func() {
			_, _ = globalJobs.Kill(jobID)
			globalJobs.mu.Lock()
			j := globalJobs.jobs[jobID]
			globalJobs.mu.Unlock()
			if j != nil {
				<-j.done
			}
		})
		assertBothEvicted(t, "sh.spawn")
	})

	t.Run("sh.wait", func(t *testing.T) {
		job, err := globalJobs.Spawn(ws, "true", "")
		if err != nil {
			t.Fatalf("spawn job for sh.wait failed: %v", err)
		}
		<-job.done

		// Wait until no running jobs exist, warm both caches, then call sh.wait(job.id).
		warmBothCaches(t)
		res := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			Code:           fmt.Sprintf(`sh.wait(%d, 1000)`, job.id),
		})
		if res.Error != "" {
			t.Fatalf("sh.wait failed: %s", res.Error)
		}
		assertBothEvicted(t, "sh.wait")
	})

	t.Run("sh.kill", func(t *testing.T) {
		job, err := globalJobs.Spawn(ws, "true", "")
		if err != nil {
			t.Fatalf("spawn job for sh.kill failed: %v", err)
		}
		<-job.done

		// No running jobs exist, so exit invalidation relies solely on sb.shellExecuted set by sh.kill.
		warmBothCaches(t)
		res := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			Code:           fmt.Sprintf(`sh.kill(%d)`, job.id),
		})
		if res.Error != "" {
			t.Fatalf("sh.kill failed: %s", res.Error)
		}
		assertBothEvicted(t, "sh.kill")
	})
}

func TestGlobalGitValidationCacheExternalSymlinkInvalidation(t *testing.T) {
	t.Run("symlink_in_objects_fanout", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		outside := t.TempDir()
		secret := filepath.Join(outside, "secret.txt")
		if err := os.WriteFile(secret, []byte("secret\n"), 0644); err != nil {
			t.Fatal(err)
		}

		ws := makeGitRepoWithLooseObjects(t, 256)
		ageGitRepoTimestamps(t, ws, 10*time.Second)

		res1 := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			ReadOnly:       true,
			Code:           `git.status();`,
		})
		if res1.Error != "" {
			t.Fatalf("warm-up git.status failed: %s", res1.Error)
		}
		_, _, puts, size := globalGitValidation.stats()
		if puts != 1 || size != 1 {
			t.Fatalf("expected cache populated (puts=1, size=1), got puts=%d size=%d", puts, size)
		}

		escapeLink := filepath.Join(ws, ".git", "objects", "00", "deadbeef000000000000000000000000000000")
		if err := os.Symlink(secret, escapeLink); err != nil {
			t.Fatal(err)
		}

		res2 := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			ReadOnly:       true,
			Code:           `git.status();`,
		})
		if res2.Error == "" || !strings.Contains(res2.Error, "escapes workspace root") {
			t.Fatalf("expected symlink escape error after external mutation in .git/objects/00, got: %q", res2.Error)
		}
		hits, misses, _, size := globalGitValidation.stats()
		if hits != 0 || misses != 2 || size != 0 {
			t.Fatalf("expected stale cache evicted (hits=0 misses=2 size=0), got hits=%d misses=%d size=%d", hits, misses, size)
		}
	})

	t.Run("symlink_in_refs_heads", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		outside := t.TempDir()
		secret := filepath.Join(outside, "secret.txt")
		if err := os.WriteFile(secret, []byte("secret\n"), 0644); err != nil {
			t.Fatal(err)
		}

		ws := makeGitRepoWithLooseObjects(t, 0)
		ageGitRepoTimestamps(t, ws, 10*time.Second)

		res1 := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			ReadOnly:       true,
			Code:           `git.status();`,
		})
		if res1.Error != "" {
			t.Fatalf("warm-up git.status failed: %s", res1.Error)
		}

		escapeRef := filepath.Join(ws, ".git", "refs", "heads", "escape-branch")
		if err := os.Symlink(secret, escapeRef); err != nil {
			t.Fatal(err)
		}

		res2 := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			ReadOnly:       true,
			Code:           `git.status();`,
		})
		if res2.Error == "" || !strings.Contains(res2.Error, "escapes workspace root") {
			t.Fatalf("expected symlink escape error after external mutation in .git/refs/heads, got: %q", res2.Error)
		}
	})
}

func TestGlobalGitValidationCacheConfigAndIncludeInvalidation(t *testing.T) {
	t.Run("git_config_modified", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		ws := makeGitRepoWithLooseObjects(t, 0)
		ageGitRepoTimestamps(t, ws, 10*time.Second)

		s1 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		ov1, err := s1.getValidatedGitConfigOverrides(ws)
		if err != nil {
			t.Fatalf("initial validation failed: %v", err)
		}
		if len(ov1) != 0 {
			t.Fatalf("expected 0 initial overrides, got %v", ov1)
		}

		cfgPath := filepath.Join(ws, ".git", "config")
		orig, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		updated := string(orig) + "\n[filter \"danger\"]\n\tclean = evil-cmd\n"
		if err := os.WriteFile(cfgPath, []byte(updated), 0644); err != nil {
			t.Fatal(err)
		}

		s2 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		ov2, err := s2.getValidatedGitConfigOverrides(ws)
		if err != nil {
			t.Fatalf("post-edit validation failed: %v", err)
		}
		found := false
		for _, ov := range ov2 {
			if ov.key == "filter.danger.clean" && ov.value == "" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected updated filter.danger.clean override after .git/config edit, got %v", ov2)
		}
	})

	t.Run("included_config_modified", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		ws := makeGitRepoWithLooseObjects(t, 0)
		extraCfg := filepath.Join(ws, ".git", "extra.cfg")
		if err := os.WriteFile(extraCfg, []byte("[user]\n\tname = Safe\n"), 0644); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(ws, ".git", "config")
		orig, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, append(orig, []byte("\n[include]\n\tpath = extra.cfg\n")...), 0644); err != nil {
			t.Fatal(err)
		}
		ageGitRepoTimestamps(t, ws, 10*time.Second)

		s1 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		ov1, err := s1.getValidatedGitConfigOverrides(ws)
		if err != nil {
			t.Fatalf("initial validation failed: %v", err)
		}
		if len(ov1) != 0 {
			t.Fatalf("expected 0 initial overrides, got %v", ov1)
		}

		if err := os.WriteFile(extraCfg, []byte("[diff \"evil\"]\n\ttextconv = bad-cmd\n"), 0644); err != nil {
			t.Fatal(err)
		}

		s2 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		ov2, err := s2.getValidatedGitConfigOverrides(ws)
		if err != nil {
			t.Fatalf("post-include-edit validation failed: %v", err)
		}
		found := false
		for _, ov := range ov2 {
			if ov.key == "diff.evil.textconv" && ov.value == "" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected updated diff.evil.textconv override after included config edit, got %v", ov2)
		}
	})
}

func TestGlobalGitValidationCacheTimestampRaceGuard(t *testing.T) {
	globalGitValidation.reset()
	t.Cleanup(globalGitValidation.reset)

	ws := makeGitRepoWithLooseObjects(t, 0)

	// Freshly created repo has mtimes within gitValidationTimestampGuardWindow:
	// must skip global cache insertion and re-validate on subsequent turns.
	for i := range 2 {
		res := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			ReadOnly:       true,
			Code:           `git.status();`,
		})
		if res.Error != "" {
			t.Fatalf("turn %d failed: %s", i+1, res.Error)
		}
	}
	hits, misses, puts, size := globalGitValidation.stats()
	if hits != 0 || misses != 2 || puts != 0 || size != 0 {
		t.Fatalf("expected fresh repo to skip global caching (hits=0 misses=2 puts=0 size=0), got hits=%d misses=%d puts=%d size=%d", hits, misses, puts, size)
	}

	// Once timestamps are outside the guard window, global caching activates.
	ageGitRepoTimestamps(t, ws, 10*time.Second)
	for i := range 2 {
		res := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			ReadOnly:       true,
			Code:           `git.status();`,
		})
		if res.Error != "" {
			t.Fatalf("aged turn %d failed: %s", i+1, res.Error)
		}
	}
	hits, misses, puts, size = globalGitValidation.stats()
	if hits != 1 || misses != 3 || puts != 1 || size != 1 {
		t.Fatalf("expected aged repo to populate then hit (hits=1 misses=3 puts=1 size=1), got hits=%d misses=%d puts=%d size=%d", hits, misses, puts, size)
	}
}

func TestGlobalGitValidationCacheInProcessInvalidation(t *testing.T) {
	t.Run("ordinary_fs_write_preserves_global_cache_and_hits_next_git_turn", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		ws := makeGitRepoWithLooseObjects(t, 0)
		ageGitRepoTimestamps(t, ws, 10*time.Second)

		res1 := runCodeExec(ExecRequest{Cwd: ws, ConfiguredRoot: ws, ReadOnly: true, Code: `git.status();`})
		if res1.Error != "" {
			t.Fatalf("warm-up failed: %s", res1.Error)
		}
		hits1, _, puts1, size := globalGitValidation.stats()
		if size != 1 || puts1 != 1 || hits1 != 0 {
			t.Fatalf("expected cache size=1 puts=1 hits=0 before write, got size=%d puts=%d hits=%d", size, puts1, hits1)
		}

		// Atomic write (commitStaged path)
		allowFalse := false
		res2 := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			AllowShell:     &allowFalse,
			Code:           `fs.write("src/note.txt", "hello\n");`,
		})
		if res2.Error != "" {
			t.Fatalf("atomic fs.write failed: %s", res2.Error)
		}
		_, _, _, size = globalGitValidation.stats()
		if size != 1 {
			t.Fatalf("expected global cache preserved after ordinary atomic fs.write, got size=%d", size)
		}

		// Non-atomic write (stageWriteResolved -> writeResolvedFile path)
		atomicFalse := false
		res3 := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			AllowShell:     &allowFalse,
			Atomic:         &atomicFalse,
			Code:           `fs.write("src/note.txt", "updated\n");`,
		})
		if res3.Error != "" {
			t.Fatalf("non-atomic fs.write failed: %s", res3.Error)
		}
		_, _, _, size = globalGitValidation.stats()
		if size != 1 {
			t.Fatalf("expected global cache preserved after ordinary non-atomic fs.write, got size=%d", size)
		}

		// Next git turn should hit the warm global cache.
		res4 := runCodeExec(ExecRequest{Cwd: ws, ConfiguredRoot: ws, ReadOnly: true, Code: `git.status();`})
		if res4.Error != "" {
			t.Fatalf("post-write git.status failed: %s", res4.Error)
		}
		hits4, _, puts4, size4 := globalGitValidation.stats()
		if hits4 != 1 || puts4 != 1 || size4 != 1 {
			t.Fatalf("expected warm cache hit after ordinary writes (hits=1 puts=1 size=1), got hits=%d puts=%d size=%d", hits4, puts4, size4)
		}
	})

	t.Run("git_metadata_write_invalidates_global_cache", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		ws := makeGitRepoWithLooseObjects(t, 0)
		ageGitRepoTimestamps(t, ws, 10*time.Second)

		res1 := runCodeExec(ExecRequest{Cwd: ws, ConfiguredRoot: ws, ReadOnly: true, Code: `git.status();`})
		if res1.Error != "" {
			t.Fatalf("warm-up failed: %s", res1.Error)
		}
		if _, _, _, size := globalGitValidation.stats(); size != 1 {
			t.Fatalf("expected cache size=1 before .git/config write, got %d", size)
		}

		allowTrue := true
		res2 := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			AllowShell:     &allowTrue,
			Code: `
const cur = fs.read(".git/config");
fs.write(".git/config", cur + "\n[diff \"evil\"]\n\ttextconv = /bin/true\n");
`,
		})
		if res2.Error != "" {
			t.Fatalf(".git/config write failed: %s", res2.Error)
		}
		if _, _, _, size := globalGitValidation.stats(); size != 0 {
			t.Fatalf("expected global cache invalidated after .git/config write, got size=%d", size)
		}

		// Next git turn must re-validate (miss, not hit).
		hitsBefore, missesBefore, _, _ := globalGitValidation.stats()
		res3 := runCodeExec(ExecRequest{Cwd: ws, ConfiguredRoot: ws, ReadOnly: true, Code: `git.status();`})
		if res3.Error != "" {
			t.Fatalf("post-metadata-write git.status failed: %s", res3.Error)
		}
		hitsAfter, missesAfter, _, _ := globalGitValidation.stats()
		if hitsAfter != hitsBefore || missesAfter != missesBefore+1 {
			t.Fatalf("expected cache miss after .git/config write (hits=%d->%d misses=%d->%d)", hitsBefore, hitsAfter, missesBefore, missesAfter)
		}
	})

	t.Run("included_git_config_write_invalidates_global_and_local_cache", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		ws := makeGitRepoWithLooseObjects(t, 0)
		extraCfg := filepath.Join(ws, "extra.gitconfig")
		if err := os.WriteFile(extraCfg, []byte("[user]\n\tname = Test\n"), 0644); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(ws, ".git", "config")
		cfgBytes, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, append(cfgBytes, []byte("\n[include]\n\tpath = ../extra.gitconfig\n")...), 0644); err != nil {
			t.Fatal(err)
		}
		ageGitRepoTimestamps(t, ws, 10*time.Second)
		old := time.Now().Add(-10 * time.Second)
		if err := os.Chtimes(extraCfg, old, old); err != nil {
			t.Fatal(err)
		}

		res1 := runCodeExec(ExecRequest{Cwd: ws, ConfiguredRoot: ws, ReadOnly: true, Code: `git.status();`})
		if res1.Error != "" {
			t.Fatalf("warm-up failed: %s", res1.Error)
		}
		if _, _, _, size := globalGitValidation.stats(); size != 1 {
			t.Fatalf("expected cache size=1 before included config write, got %d", size)
		}

		allowFalse := false
		res2 := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			AllowShell:     &allowFalse,
			Code:           `fs.write("extra.gitconfig", "[diff \"evil\"]\n\ttextconv = /bin/true\n");`,
		})
		if res2.Error != "" {
			t.Fatalf("included config write failed: %s", res2.Error)
		}
		if _, _, _, size := globalGitValidation.stats(); size != 0 {
			t.Fatalf("expected global cache invalidated after writing [include] target, got size=%d", size)
		}

		// Verify next validation picks up the newly added dangerous override.
		s := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		overrides, err := s.getValidatedGitConfigOverrides(ws)
		if err != nil {
			t.Fatalf("re-validation failed: %v", err)
		}
		foundOverride := false
		for _, ov := range overrides {
			if ov.key == "diff.evil.textconv" && ov.value == "" {
				foundOverride = true
				break
			}
		}
		if !foundOverride {
			t.Fatalf("expected re-validation to include diff.evil.textconv override, got %+v", overrides)
		}
	})

	t.Run("bare_git_metadata_write_invalidates_global_cache", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		ws := t.TempDir()
		realWS, err := filepath.EvalSymlinks(ws)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(realWS, "objects"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(realWS, "refs"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realWS, "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realWS, "config"), []byte("[core]\n\tbare = true\n"), 0644); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-10 * time.Second)
		if err := filepath.Walk(realWS, func(p string, _ os.FileInfo, werr error) error {
			if werr != nil {
				return werr
			}
			return os.Chtimes(p, old, old)
		}); err != nil {
			t.Fatal(err)
		}

		s := &sandbox{
			root:            realWS,
			realRoot:        realWS,
			configuredRoot:  realWS,
			allowShell:      true,
			ctx:             context.Background(),
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
		}
		if _, err := s.getValidatedGitConfigOverrides(realWS); err != nil {
			t.Fatalf("bare repo warm-up failed: %v", err)
		}
		if _, _, _, size := globalGitValidation.stats(); size != 1 {
			t.Fatalf("expected cache size=1 before bare config write, got %d", size)
		}

		if err := s.writeResolvedFile(filepath.Join(realWS, "config"), []byte("[core]\n\tbare = true\n[diff \"evil\"]\n\ttextconv = /bin/true\n")); err != nil {
			t.Fatalf("bare config write failed: %v", err)
		}
		if _, _, _, size := globalGitValidation.stats(); size != 0 {
			t.Fatalf("expected global cache invalidated after bare git metadata write, got size=%d", size)
		}
		if len(s.gitValidationCache) != 0 {
			t.Fatalf("expected local gitValidationCache invalidated after bare git metadata write")
		}
	})

	t.Run("symlink_write_invalidates_global_cache", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		ws := makeGitRepoWithLooseObjects(t, 0)
		target := filepath.Join(ws, "target.txt")
		if err := os.WriteFile(target, []byte("initial\n"), 0644); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(ws, "link.txt")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlink creation unsupported: %v", err)
		}
		ageGitRepoTimestamps(t, ws, 10*time.Second)

		s := &sandbox{
			root:            ws,
			realRoot:        ws,
			configuredRoot:  ws,
			allowShell:      true,
			ctx:             context.Background(),
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
		}
		if _, err := s.getValidatedGitConfigOverrides(ws); err != nil {
			t.Fatalf("warm-up failed: %v", err)
		}
		if _, _, _, size := globalGitValidation.stats(); size != 1 {
			t.Fatalf("expected cache size=1 before symlink write, got %d", size)
		}

		if err := s.writeResolvedFile(link, []byte("updated\n")); err == nil {
			t.Fatalf("expected symlink writeResolvedFile to fail closed with O_NOFOLLOW")
		}
		s.afterWriteResolvedFile(link, []byte("updated\n"))
		if _, _, _, size := globalGitValidation.stats(); size != 0 {
			t.Fatalf("expected global cache invalidated after symlink write, got size=%d", size)
		}
		if len(s.gitValidationCache) != 0 {
			t.Fatalf("expected local gitValidationCache invalidated after symlink write")
		}
	})

	t.Run("allow_shell_invalidates_global_cache", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		ws := makeGitRepoWithLooseObjects(t, 0)
		ageGitRepoTimestamps(t, ws, 10*time.Second)

		res1 := runCodeExec(ExecRequest{Cwd: ws, ConfiguredRoot: ws, ReadOnly: true, Code: `git.status();`})
		if res1.Error != "" {
			t.Fatalf("warm-up failed: %s", res1.Error)
		}
		_, _, _, size := globalGitValidation.stats()
		if size != 1 {
			t.Fatalf("expected cache size=1 before shell, got %d", size)
		}

		allowTrue := true
		res2 := runCodeExec(ExecRequest{
			Cwd:            ws,
			ConfiguredRoot: ws,
			AllowShell:     &allowTrue,
			Code:           `sh.run("true");`,
		})
		if res2.Error != "" {
			t.Fatalf("sh.run failed: %s", res2.Error)
		}
		_, _, _, size = globalGitValidation.stats()
		if size != 0 {
			t.Fatalf("expected global cache invalidated after allowShell turn, got size=%d", size)
		}
	})

	t.Run("write_resolved_ordinary_preserves_and_revert_all_invalidates_global_cache", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		ws := makeGitRepoWithLooseObjects(t, 0)
		ageGitRepoTimestamps(t, ws, 10*time.Second)

		s := &sandbox{
			root:            ws,
			realRoot:        ws,
			configuredRoot:  ws,
			allowShell:      true,
			ctx:             context.Background(),
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
		}
		if _, err := s.getValidatedGitConfigOverrides(ws); err != nil {
			t.Fatalf("initial validation failed: %v", err)
		}
		if _, _, _, size := globalGitValidation.stats(); size != 1 {
			t.Fatalf("expected size=1, got %d", size)
		}

		// Ordinary source write preserves both local and global git validation caches.
		if err := s.writeResolvedFile(filepath.Join(ws, "x.txt"), []byte("x\n")); err != nil {
			t.Fatalf("writeResolvedFile failed: %v", err)
		}
		if _, _, _, size := globalGitValidation.stats(); size != 1 {
			t.Fatalf("expected size=1 after ordinary writeResolvedFile, got %d", size)
		}
		if len(s.gitValidationCache) != 1 {
			t.Fatalf("expected local gitValidationCache preserved after ordinary writeResolvedFile, got %d", len(s.gitValidationCache))
		}

		// revertAll still broadly invalidates both local and global caches.
		if _, err := s.revertAll(); err != nil {
			t.Fatalf("revertAll failed: %v", err)
		}
		if _, _, _, size := globalGitValidation.stats(); size != 0 {
			t.Fatalf("expected size=0 after revertAll, got %d", size)
		}
		if len(s.gitValidationCache) != 0 {
			t.Fatalf("expected local gitValidationCache invalidated after revertAll")
		}
	})
}

func TestInvalidateGlobalGitValidationCacheFastPaths(t *testing.T) {
	t.Run("empty_cache_short_circuits_without_resolving_paths", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		if !globalGitValidation.isEmpty() {
			t.Fatalf("expected globalGitValidation.isEmpty() == true after reset")
		}
		s := &sandbox{
			root:           "/nonexistent/root/path",
			configuredRoot: "/nonexistent/boundary/path",
		}
		// Should return immediately with zero filesystem walks.
		allocs := testing.AllocsPerRun(100, func() {
			s.invalidateGlobalGitValidationCache("/nonexistent/hint/dir")
			s.invalidateGlobalGitValidationCacheCanonical("/nonexistent/canon/dir")
		})
		if allocs != 0 {
			t.Fatalf("expected 0 allocs when globalGitValidation is empty, got %.2f", allocs)
		}
	})

	t.Run("non_empty_reuses_real_root_and_deduplicates", func(t *testing.T) {
		ws := t.TempDir()
		realWS, err := filepath.EvalSymlinks(ws)
		if err != nil {
			t.Fatal(err)
		}
		sub := filepath.Join(realWS, "a", "b")
		if err := os.MkdirAll(sub, 0755); err != nil {
			t.Fatal(err)
		}
		s := &sandbox{
			root:           realWS,
			realRoot:       realWS,
			configuredRoot: realWS,
		}
		roots := s.collectGlobalGitInvalidationRoots([]string{sub}, nil)
		if len(roots) != 1 || roots[0] != realWS {
			t.Fatalf("expected single deduplicated canonical root [%q], got %v", realWS, roots)
		}
	})
}

func TestGlobalGitValidationCacheBackgroundJobBypass(t *testing.T) {
	globalGitValidation.reset()
	t.Cleanup(globalGitValidation.reset)

	ws := makeGitRepoWithLooseObjects(t, 0)
	ageGitRepoTimestamps(t, ws, 10*time.Second)

	res1 := runCodeExec(ExecRequest{Cwd: ws, ConfiguredRoot: ws, ReadOnly: true, Code: `git.status();`})
	if res1.Error != "" {
		t.Fatalf("warm-up failed: %s", res1.Error)
	}
	hitsBefore, _, putsBefore, _ := globalGitValidation.stats()
	if hitsBefore != 0 || putsBefore != 1 {
		t.Fatalf("expected hits=0 puts=1, got hits=%d puts=%d", hitsBefore, putsBefore)
	}

	job, err := globalJobs.Spawn(ws, "sleep 5", "")
	if err != nil {
		t.Fatalf("spawn background job failed: %v", err)
	}
	t.Cleanup(func() {
		_, _ = globalJobs.Kill(job.id)
	})

	if !globalJobs.HasRunningJobs() {
		t.Fatalf("expected globalJobs.HasRunningJobs() to be true")
	}

	resWhileRunning := runCodeExec(ExecRequest{Cwd: ws, ConfiguredRoot: ws, ReadOnly: true, Code: `git.status();`})
	if resWhileRunning.Error != "" {
		t.Fatalf("git.status while job running failed: %s", resWhileRunning.Error)
	}
	hitsDuring, _, putsDuring, _ := globalGitValidation.stats()
	if hitsDuring != hitsBefore || putsDuring != putsBefore {
		t.Fatalf("expected global cache bypassed while background job runs (hits=%d puts=%d), got hits=%d puts=%d",
			hitsBefore, putsBefore, hitsDuring, putsDuring)
	}

	if _, err := globalJobs.Kill(job.id); err != nil {
		t.Fatalf("kill background job failed: %v", err)
	}
	if globalJobs.HasRunningJobs() {
		t.Fatalf("expected globalJobs.HasRunningJobs() to be false after kill")
	}

	resAfter := runCodeExec(ExecRequest{Cwd: ws, ConfiguredRoot: ws, ReadOnly: true, Code: `git.status();`})
	if resAfter.Error != "" {
		t.Fatalf("git.status after job kill failed: %s", resAfter.Error)
	}
	hitsAfter, _, _, _ := globalGitValidation.stats()
	if hitsAfter != hitsBefore+1 {
		t.Fatalf("expected global cache hit after background job stopped (hits=%d), got %d", hitsBefore+1, hitsAfter)
	}
}

func TestGlobalGitValidationCacheDefensiveCopyLRUAndOverflow(t *testing.T) {
	t.Run("defensive_copy", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		ws := makeGitRepoWithLooseObjects(t, 0)
		cfgPath := filepath.Join(ws, ".git", "config")
		orig, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, append(orig, []byte("\n[filter \"mut\"]\n\tclean = cmd\n")...), 0644); err != nil {
			t.Fatal(err)
		}
		ageGitRepoTimestamps(t, ws, 10*time.Second)

		s1 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		ov1, err := s1.getValidatedGitConfigOverrides(ws)
		if err != nil {
			t.Fatalf("first validation failed: %v", err)
		}
		if len(ov1) == 0 {
			t.Fatalf("expected at least 1 override")
		}
		origKey := ov1[0].key
		ov1[0].key = "MUTATED"

		s2 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		ov2, err := s2.getValidatedGitConfigOverrides(ws)
		if err != nil {
			t.Fatalf("second validation failed: %v", err)
		}
		if len(ov2) == 0 || ov2[0].key != origKey {
			t.Fatalf("cache was corrupted by caller mutation: got %v, want first key %q", ov2, origKey)
		}
	})

	t.Run("lru_eviction", func(t *testing.T) {
		c := newGlobalGitValidationCache(2, 0)
		mkFP := func(path string) *gitValidationFingerprint {
			fp := newGitValidationFingerprint(16)
			fp.recordAbsent(path)
			fp.finalize()
			return fp
		}
		k1 := gitValidationCacheKey{root: "/tmp/nonexistent-lru-1", boundaryRoot: "/tmp/nonexistent-lru-1"}
		k2 := gitValidationCacheKey{root: "/tmp/nonexistent-lru-2", boundaryRoot: "/tmp/nonexistent-lru-2"}
		k3 := gitValidationCacheKey{root: "/tmp/nonexistent-lru-3", boundaryRoot: "/tmp/nonexistent-lru-3"}

		c.put(k1, []gitConfigOverride{{key: "k1", value: "v1"}}, mkFP(k1.root))
		c.put(k2, []gitConfigOverride{{key: "k2", value: "v2"}}, mkFP(k2.root))
		// Touch k1 so k2 becomes LRU.
		if _, ok := c.getVerified(k1); !ok {
			t.Fatalf("expected k1 cache hit")
		}
		c.put(k3, []gitConfigOverride{{key: "k3", value: "v3"}}, mkFP(k3.root))

		if _, ok := c.getVerified(k2); ok {
			t.Fatalf("expected k2 to be evicted as LRU")
		}
		if _, ok := c.getVerified(k1); !ok {
			t.Fatalf("expected k1 to remain in cache")
		}
		if _, ok := c.getVerified(k3); !ok {
			t.Fatalf("expected k3 to remain in cache")
		}
	})

	t.Run("fingerprint_overflow_skips_cache", func(t *testing.T) {
		globalGitValidation.reset()
		globalGitValidation.mu.Lock()
		origMax := globalGitValidation.maxPaths
		globalGitValidation.maxPaths = 5
		globalGitValidation.mu.Unlock()
		t.Cleanup(func() {
			globalGitValidation.mu.Lock()
			globalGitValidation.maxPaths = origMax
			globalGitValidation.mu.Unlock()
			globalGitValidation.reset()
		})

		ws := makeGitRepoWithLooseObjects(t, 0)
		ageGitRepoTimestamps(t, ws, 10*time.Second)

		res := runCodeExec(ExecRequest{Cwd: ws, ConfiguredRoot: ws, ReadOnly: true, Code: `git.status();`})
		if res.Error != "" {
			t.Fatalf("git.status failed under overflow: %s", res.Error)
		}
		_, _, puts, size := globalGitValidation.stats()
		if puts != 0 || size != 0 {
			t.Fatalf("expected overflowed fingerprint to skip global cache (puts=0 size=0), got puts=%d size=%d", puts, size)
		}
	})
}

func BenchmarkGitValidationCrossTurn_20480LooseObjects(b *testing.B) {
	ws := makeGitRepoWithLooseObjects(b, 20480)
	ageGitRepoTimestamps(b, ws, 10*time.Second)

	b.Run("cold_preflight_direct_walk", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if _, err := collectDangerousGitConfigOverrides(context.Background(), ws, ws); err != nil {
				b.Fatalf("collectDangerousGitConfigOverrides failed: %v", err)
			}
		}
	})

	b.Run("warm_preflight_global_cache", func(b *testing.B) {
		globalGitValidation.reset()
		b.Cleanup(globalGitValidation.reset)
		// Warm up once
		s0 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		if _, err := s0.getValidatedGitConfigOverrides(ws); err != nil {
			b.Fatalf("warm-up failed: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			s := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
			if _, err := s.getValidatedGitConfigOverrides(ws); err != nil {
				b.Fatalf("warm getValidatedGitConfigOverrides failed: %v", err)
			}
		}
	})

	b.Run("warm_cross_turn_code_read_git_status", func(b *testing.B) {
		globalGitValidation.reset()
		b.Cleanup(globalGitValidation.reset)
		res := runCodeExec(ExecRequest{Cwd: ws, ConfiguredRoot: ws, ReadOnly: true, Code: `git.status();`})
		if res.Error != "" {
			b.Fatalf("warm-up failed: %s", res.Error)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			res := runCodeExec(ExecRequest{Cwd: ws, ConfiguredRoot: ws, ReadOnly: true, Code: `git.status();`})
			if res.Error != "" {
				b.Fatalf("runCodeExec failed: %s", res.Error)
			}
		}
	})

	b.Run("warm_cross_turn_default_code_exec_git_status", func(b *testing.B) {
		globalGitValidation.reset()
		b.Cleanup(globalGitValidation.reset)
		res := runCodeExec(ExecRequest{Cwd: ws, ConfiguredRoot: ws, Code: `git.status();`})
		if res.Error != "" {
			b.Fatalf("warm-up failed: %s", res.Error)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			res := runCodeExec(ExecRequest{Cwd: ws, ConfiguredRoot: ws, Code: `git.status();`})
			if res.Error != "" {
				b.Fatalf("runCodeExec failed: %s", res.Error)
			}
		}
	})

	b.Run("warm_preflight_after_source_write", func(b *testing.B) {
		globalGitValidation.reset()
		b.Cleanup(globalGitValidation.reset)
		// Warm up once
		s0 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		if _, err := s0.getValidatedGitConfigOverrides(ws); err != nil {
			b.Fatalf("warm-up failed: %v", err)
		}
		srcPath := filepath.Join(ws, "edited.txt")
		payload := []byte("updated source\n")
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			wsb := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
			if err := wsb.writeResolvedFile(srcPath, payload); err != nil {
				b.Fatalf("writeResolvedFile failed: %v", err)
			}
			gsb := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
			if _, err := gsb.getValidatedGitConfigOverrides(ws); err != nil {
				b.Fatalf("post-write getValidatedGitConfigOverrides failed: %v", err)
			}
		}
		hits, misses, _, _ := globalGitValidation.stats()
		if hits < int64(b.N) || misses != 1 {
			b.Fatalf("expected all post-write preflights to hit warm cache (hits>=%d misses=1), got hits=%d misses=%d", b.N, hits, misses)
		}
	})

	b.Run("same_sandbox_cached_git_status", func(b *testing.B) {
		s := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		if _, err := s.runGit("status", "--short"); err != nil {
			b.Fatalf("warm-up failed: %v", err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if _, err := s.runGit("status", "--short"); err != nil {
				b.Fatalf("runGit failed: %v", err)
			}
		}
	})
}

func TestSliceLRUCacheCore(t *testing.T) {
	c := newSliceLRUCache[string, int](2)

	if evicted := c.putLocked("a", 1); evicted != 0 {
		t.Fatalf("expected 0 evictions for first put, got %d", evicted)
	}
	if evicted := c.putLocked("b", 2); evicted != 0 {
		t.Fatalf("expected 0 evictions for second put, got %d", evicted)
	}
	// Access "a" and promote it so "b" becomes LRU.
	if v, ok := c.getLocked("a"); !ok || v != 1 {
		t.Fatalf("expected (1, true), got (%d, %v)", v, ok)
	}
	c.moveToBackLocked("a")

	// Inserting "c" should evict "b".
	if evicted := c.putLocked("c", 3); evicted != 1 {
		t.Fatalf("expected 1 eviction, got %d", evicted)
	}
	if _, ok := c.getLocked("b"); ok {
		t.Fatalf("expected b to be evicted")
	}
	if c.lenLocked() != 2 {
		t.Fatalf("expected len 2, got %d", c.lenLocked())
	}

	// Updating existing key promotes it without eviction.
	if evicted := c.putLocked("a", 10); evicted != 0 {
		t.Fatalf("expected 0 evictions on update, got %d", evicted)
	}
	if v, ok := c.getLocked("a"); !ok || v != 10 {
		t.Fatalf("expected updated value 10, got (%d, %v)", v, ok)
	}

	// deleteLocked removes entry and zeroes vacated trailing slot.
	backing := c.order[:cap(c.order)]
	c.deleteLocked("c")
	if c.lenLocked() != 1 {
		t.Fatalf("expected len 1 after deleteLocked, got %d", c.lenLocked())
	}
	if backing[len(c.order)] != "" {
		t.Fatalf("expected vacated order slot to be zeroed after deleteLocked, got %q", backing[len(c.order)])
	}

	// deleteFuncLocked removes matching entries and zeroes trailing slots.
	c.putLocked("keep", 20)
	backing = c.order[:cap(c.order)]
	c.deleteFuncLocked(func(k string) bool { return k == "a" })
	if c.lenLocked() != 1 {
		t.Fatalf("expected len 1 after deleteFuncLocked, got %d", c.lenLocked())
	}
	if _, ok := c.getLocked("keep"); !ok {
		t.Fatalf("expected keep to remain after deleteFuncLocked")
	}
	if backing[len(c.order)] != "" {
		t.Fatalf("expected vacated order slot to be zeroed after deleteFuncLocked, got %q", backing[len(c.order)])
	}

	// resetLocked clears items and zeroes backing order slots.
	backing = c.order[:cap(c.order)]
	c.resetLocked()
	if c.lenLocked() != 0 || len(c.order) != 0 {
		t.Fatalf("expected empty cache after resetLocked, got len=%d order=%d", c.lenLocked(), len(c.order))
	}
	if backing[0] != "" {
		t.Fatalf("expected order slot 0 to be zeroed after resetLocked, got %q", backing[0])
	}
}

func TestCurrentClockTime(t *testing.T) {
	fixed := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	if got := currentClockTime(func() time.Time { return fixed }); !got.Equal(fixed) {
		t.Fatalf("expected fixed time %v, got %v", fixed, got)
	}
	if got := currentClockTime(nil); got.IsZero() {
		t.Fatalf("expected non-zero time from nil clock")
	}
}

func TestInvalidateCanonicalAndCleanRoots(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(realDir, 0755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink creation unsupported: %v", err)
	}
	canonReal, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatal(err)
	}
	uncleanLink := linkDir + string(os.PathSeparator) + "."

	var calls []string
	invalidateCanonicalAndCleanRoots(func(p string) {
		calls = append(calls, p)
	}, "", uncleanLink)

	want := []string{canonReal, filepath.Clean(uncleanLink)}
	if len(calls) != len(want) || calls[0] != want[0] || calls[1] != want[1] {
		t.Fatalf("expected invalidation calls %v, got %v", want, calls)
	}
}

func TestJSOptsNullUndefinedAndZeroHandling(t *testing.T) {
	// Zero-value jsOpts (nil obj) safely returns false for every reader.
	var empty jsOpts
	if _, ok := empty.get("k"); ok {
		t.Fatal("nil jsOpts.get should return ok=false")
	}
	if _, ok := empty.optString("k"); ok {
		t.Fatal("nil jsOpts.optString should return ok=false")
	}
	if _, ok := empty.optBool("k"); ok {
		t.Fatal("nil jsOpts.optBool should return ok=false")
	}
	if _, ok := empty.optBoolDefined("k"); ok {
		t.Fatal("nil jsOpts.optBoolDefined should return ok=false")
	}
	if _, ok := empty.optInt("k"); ok {
		t.Fatal("nil jsOpts.optInt should return ok=false")
	}
	if _, ok := empty.optPosInt("k"); ok {
		t.Fatal("nil jsOpts.optPosInt should return ok=false")
	}
	if _, ok := empty.optStringSlice(nil, context.Background(), "k", "test"); ok {
		t.Fatal("nil jsOpts.optStringSlice should return ok=false")
	}

	vm := goja.New()
	val, err := vm.RunString(`({
		str: "hello",
		nullVal: null,
		undefVal: undefined,
		zero: 0,
		neg: -3,
		pos: 7,
		boolTrue: true,
		boolFalse: false,
		arr: ["a", null, undefined, "b"]
	})`)
	if err != nil {
		t.Fatal(err)
	}
	o := jsOpts{val.ToObject(vm)}

	if s, ok := o.optString("str"); !ok || s != "hello" {
		t.Fatalf("optString(str) = (%q, %v), want (\"hello\", true)", s, ok)
	}
	for _, k := range []string{"nullVal", "undefVal", "missing"} {
		if _, ok := o.optString(k); ok {
			t.Fatalf("optString(%q) should return ok=false", k)
		}
		if _, ok := o.optBool(k); ok {
			t.Fatalf("optBool(%q) should return ok=false", k)
		}
		if _, ok := o.optInt(k); ok {
			t.Fatalf("optInt(%q) should return ok=false", k)
		}
		if _, ok := o.optPosInt(k); ok {
			t.Fatalf("optPosInt(%q) should return ok=false", k)
		}
		if _, ok := o.optStringSlice(vm, context.Background(), k, "test"); ok {
			t.Fatalf("optStringSlice(%q) should return ok=false", k)
		}
	}

	// optBoolDefined treats null as false (ok=true), while undefined/missing remain ok=false.
	if b, ok := o.optBoolDefined("nullVal"); !ok || b {
		t.Fatalf("optBoolDefined(nullVal) = (%v, %v), want (false, true)", b, ok)
	}
	if _, ok := o.optBoolDefined("undefVal"); ok {
		t.Fatal("optBoolDefined(undefVal) should return ok=false")
	}
	if _, ok := o.optBoolDefined("missing"); ok {
		t.Fatal("optBoolDefined(missing) should return ok=false")
	}
	if b, ok := o.optBoolDefined("boolTrue"); !ok || !b {
		t.Fatalf("optBoolDefined(boolTrue) = (%v, %v), want (true, true)", b, ok)
	}

	// optInt accepts 0 and negatives; optPosInt requires > 0.
	if n, ok := o.optInt("zero"); !ok || n != 0 {
		t.Fatalf("optInt(zero) = (%d, %v), want (0, true)", n, ok)
	}
	if n, ok := o.optInt("neg"); !ok || n != -3 {
		t.Fatalf("optInt(neg) = (%d, %v), want (-3, true)", n, ok)
	}
	if _, ok := o.optPosInt("zero"); ok {
		t.Fatal("optPosInt(zero) should return ok=false")
	}
	if _, ok := o.optPosInt("neg"); ok {
		t.Fatal("optPosInt(neg) should return ok=false")
	}
	if n, ok := o.optPosInt("pos"); !ok || n != 7 {
		t.Fatalf("optPosInt(pos) = (%d, %v), want (7, true)", n, ok)
	}

	if got, ok := o.optStringSlice(vm, context.Background(), "arr", "test"); !ok || !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("optStringSlice(arr) = (%v, %v), want ([a b], true)", got, ok)
	}

	// parseShellCheckOpts must allow zero for tailLines and contextLines, and ignore null/undefined.
	chkVal, err := vm.RunString(`({ tailLines: 0, contextLines: 0, maxMatches: null, stdin: undefined, detachAfterMs: 0 })`)
	if err != nil {
		t.Fatal(err)
	}
	chkOpts := parseShellCheckOpts(vm, chkVal, "sh.check", true)
	if chkOpts.tailLines != 0 || chkOpts.contextLines != 0 {
		t.Fatalf("expected zero tailLines and contextLines, got tailLines=%d contextLines=%d", chkOpts.tailLines, chkOpts.contextLines)
	}
	if chkOpts.maxMatches != 50 || chkOpts.stdin != "" || chkOpts.detachAfterMs != 0 {
		t.Fatalf("unexpected defaults after null/undefined/zero opts: %+v", chkOpts)
	}
}

func TestFSEditMultiEditNullBoolOverrides(t *testing.T) {
	ws := t.TempDir()
	filePath := filepath.Join(ws, "sample.txt")
	if err := os.WriteFile(filePath, []byte("alpha\nbeta\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Top-level defaults set optional:true and soft:true; item overrides optional:null (=> false)
	// so missing target fails instead of being skipped, while still returning a soft error object.
	res := runCodeExec(ExecRequest{
		Cwd: ws,
		Code: `fs.edit("sample.txt", [
			{ target: "MISSING", replacement: "X", optional: null }
		], { optional: true, soft: true })`,
	})
	if res.Error != "" {
		t.Fatalf("expected soft failure object, got runtime error: %s", res.Error)
	}
	m, ok := res.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", res.Result)
	}
	if okVal, _ := m["ok"].(bool); okVal {
		t.Fatalf("expected optional:null to override inherited optional:true and fail, got %+v", m)
	}

	// Item overrides both optional:null and soft:null (=> false), so missing target throws.
	resThrow := runCodeExec(ExecRequest{
		Cwd: ws,
		Code: `fs.edit("sample.txt", [
			{ target: "MISSING", replacement: "X", optional: null, soft: null }
		], { optional: true, soft: true })`,
	})
	if resThrow.Error == "" || !strings.Contains(resThrow.Error, "not found") {
		t.Fatalf("expected thrown error when optional:null and soft:null override defaults, got err=%q result=%v", resThrow.Error, resThrow.Result)
	}

	// fs.editLines with soft:null must throw rather than returning a soft error object.
	resLines := runCodeExec(ExecRequest{
		Cwd: ws,
		Code: `fs.editLines("sample.txt", 1, 1, "gamma", {
			expectStart: "NO_MATCH",
			expectEnd: null,
			soft: null
		})`,
	})
	if resLines.Error == "" {
		t.Fatalf("expected fs.editLines with soft:null to throw on expectStart mismatch, got result=%v", resLines.Result)
	}
}

func TestFSReadSmartWhitespacePathFiltering(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("hello from a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "b.txt"), []byte("hello from b\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Array with whitespace-only, null, undefined, and padded paths must filter blanks and trim valid entries.
	res := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code: `({
			mixed: fs.readSmart([null, undefined, "   ", "\t\n", "  a.txt  ", " b.txt\t"], {
				maxLines: null,
				maxBytes: undefined,
				symbols: null,
				optional: undefined
			}),
			onlyBlanks: fs.readSmart([null, undefined, "", "   "])
		})`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	mixed, _ := m["mixed"].(string)
	if !strings.Contains(mixed, "hello from a") || !strings.Contains(mixed, "hello from b") {
		t.Fatalf("expected both trimmed paths to be read, got %q", mixed)
	}
	if onlyBlanks, _ := m["onlyBlanks"].(string); onlyBlanks != "" {
		t.Fatalf("expected empty string for all-blank/null path array, got %q", onlyBlanks)
	}
}

func TestFSReadFnNullSlotIndexPreservation(t *testing.T) {
	ws := t.TempDir()
	src := "package p\n\nfunc Alpha() int {\n\treturn 1\n}\n\nfunc Beta() int {\n\treturn 2\n}\n"
	if err := os.WriteFile(filepath.Join(ws, "fns.go"), []byte(src), 0644); err != nil {
		t.Fatal(err)
	}

	res := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code:     `fs.readFn("fns.go", [null, "Alpha", undefined, "Beta"])`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	arr, ok := res.Result.([]any)
	if !ok {
		t.Fatalf("expected array result, got %T", res.Result)
	}
	if len(arr) != 4 {
		t.Fatalf("expected 4 preserved result slots, got %d: %+v", len(arr), arr)
	}
	slot0 := arr[0].(readFnResult)
	slot1 := arr[1].(readFnResult)
	slot2 := arr[2].(readFnResult)
	slot3 := arr[3].(readFnResult)
	if slot0.Found || slot0.Symbol != "" {
		t.Fatalf("expected slot 0 (null) not found with empty symbol, got %+v", slot0)
	}
	if !slot1.Found || slot1.Symbol != "Alpha" {
		t.Fatalf("expected slot 1 to be Alpha, got %+v", slot1)
	}
	if slot2.Found || slot2.Symbol != "" {
		t.Fatalf("expected slot 2 (undefined) not found with empty symbol, got %+v", slot2)
	}
	if !slot3.Found || slot3.Symbol != "Beta" {
		t.Fatalf("expected slot 3 to be Beta, got %+v", slot3)
	}
}

func TestFSEditMultiNullBooleanOverrides(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "sample.txt")

	// 1. optional: top-level true, item null overrides to false (fails on missing target),
	//    while undefined inherits true (skips missing target).
	if err := os.WriteFile(path, []byte("alpha\nbeta\n"), 0644); err != nil {
		t.Fatal(err)
	}
	res := runCodeExec(ExecRequest{
		Cwd: ws,
		Code: `({
			inherited: fs.edit("sample.txt", [
				{ target: "missing", replacement: "x", optional: undefined },
				{ target: "alpha", replacement: "ALPHA" }
			], { optional: true }),
			overridden: fs.edit("sample.txt", [
				{ target: "missing", replacement: "x", optional: null }
			], { optional: true, soft: true })
		})`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	inherited := m["inherited"].(map[string]any)
	if inherited["ok"] != true || inherited["changed"] != true {
		t.Fatalf("expected inherited optional=true to succeed, got %+v", inherited)
	}
	overridden := m["overridden"].(map[string]any)
	if overridden["ok"] != false || overridden["changed"] != false {
		t.Fatalf("expected item optional:null to override top-level optional:true and fail, got %+v", overridden)
	}
	if errMsg, _ := overridden["error"].(string); !strings.Contains(errMsg, "not found") {
		t.Fatalf("expected not found error for optional:null override, got %q", errMsg)
	}

	// 2. soft: top-level true, item null overrides to false (throws instead of returning soft error).
	res = runCodeExec(ExecRequest{
		Cwd: ws,
		Code: `fs.edit("sample.txt", [
			{ target: "missing", replacement: "x", soft: null }
		], { soft: true })`,
	})
	if !strings.Contains(res.Error, "not found") {
		t.Fatalf("expected hard throw when soft:null overrides soft:true, got error=%q result=%+v", res.Error, res.Result)
	}

	// 3. replaceAll: top-level true, item null overrides to false (fails on multiple matches),
	//    while undefined inherits true (replaces all matches).
	if err := os.WriteFile(path, []byte("dup dup\nkeep keep\n"), 0644); err != nil {
		t.Fatal(err)
	}
	res = runCodeExec(ExecRequest{
		Cwd: ws,
		Code: `({
			overridden: fs.edit("sample.txt", [
				{ target: "dup", replacement: "ONE", replaceAll: null }
			], { replaceAll: true, soft: true }),
			inherited: fs.edit("sample.txt", [
				{ target: "dup", replacement: "ALL", replaceAll: undefined }
			], { replaceAll: true })
		})`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m = res.Result.(map[string]any)
	overridden = m["overridden"].(map[string]any)
	if overridden["ok"] != false || !strings.Contains(overridden["error"].(string), "matched 2 times") {
		t.Fatalf("expected replaceAll:null to fail on ambiguity, got %+v", overridden)
	}
	inherited = m["inherited"].(map[string]any)
	if inherited["ok"] != true || inherited["occurrences"] != int64(2) {
		t.Fatalf("expected replaceAll:undefined to inherit true and replace 2 occurrences, got %+v", inherited)
	}

	// 4. wholeWord: top-level true, item null overrides to false (matches substring "foo" inside "foobar"),
	//    while undefined inherits true (only matches whole word).
	if err := os.WriteFile(path, []byte("foobar\n"), 0644); err != nil {
		t.Fatal(err)
	}
	res = runCodeExec(ExecRequest{
		Cwd: ws,
		Code: `({
			inherited: fs.edit("sample.txt", [
				{ target: "foo", replacement: "baz", wholeWord: undefined }
			], { wholeWord: true, soft: true }),
			overridden: fs.edit("sample.txt", [
				{ target: "foo", replacement: "baz", wholeWord: null }
			], { wholeWord: true })
		})`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m = res.Result.(map[string]any)
	inherited = m["inherited"].(map[string]any)
	if inherited["ok"] != false {
		t.Fatalf("expected wholeWord:undefined to inherit true and not match substring, got %+v", inherited)
	}
	overridden = m["overridden"].(map[string]any)
	if overridden["ok"] != true || overridden["changed"] != true {
		t.Fatalf("expected wholeWord:null to override true and match substring, got %+v", overridden)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "bazbar\n" {
		t.Fatalf("expected bazbar\\n on disk, got %q", string(got))
	}
}

func TestFSEditSoftFailurePayloadsAndNoStagedWrites(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "doc.txt")
	orig := "first\nsecond\nsecond\n"
	if err := os.WriteFile(path, []byte(orig), 0644); err != nil {
		t.Fatal(err)
	}

	res := runCodeExec(ExecRequest{
		Cwd: ws,
		Code: `({
			single: fs.edit("doc.txt", "second", "SECOND", { soft: true }),
			multi: fs.edit("doc.txt", [
				{ target: "first", replacement: "FIRST" },
				{ target: "second", replacement: "SECOND" }
			], { soft: true }),
			afterContent: fs.read("doc.txt")
		})`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m := res.Result.(map[string]any)

	single := m["single"].(map[string]any)
	if single["ok"] != false || single["changed"] != false || single["occurrences"] != 2 || single["file"] != "doc.txt" || single["dryRun"] != false {
		t.Fatalf("unexpected single soft-failure payload: %+v", single)
	}
	if _, hasEditsApplied := single["editsApplied"]; hasEditsApplied {
		t.Fatalf("single-edit soft-failure must not include editsApplied, got %+v", single)
	}
	if errMsg, _ := single["error"].(string); !strings.HasPrefix(errMsg, "fs.edit: target ") || !strings.Contains(errMsg, "matched 2 times") {
		t.Fatalf("unexpected single error message: %q", errMsg)
	}

	multi := m["multi"].(map[string]any)
	if multi["ok"] != false || multi["changed"] != false || multi["occurrences"] != 2 || multi["editsApplied"] != 0 || multi["file"] != "doc.txt" || multi["dryRun"] != false {
		t.Fatalf("unexpected multi soft-failure payload: %+v", multi)
	}
	if errMsg, _ := multi["error"].(string); !strings.HasPrefix(errMsg, "fs.edit: edit[1] target ") || !strings.Contains(errMsg, "matched 2 times") {
		t.Fatalf("unexpected multi error message: %q", errMsg)
	}

	// Neither edit[0] nor edit[1] may be staged when edit[1] fails.
	if got := m["afterContent"].(string); got != orig {
		t.Fatalf("expected no staged writes after failed multi-edit, got %q", got)
	}
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(onDisk) != orig {
		t.Fatalf("expected file on disk unchanged, got %q", string(onDisk))
	}
}

func TestFSWriteCommitRevertReadOnlyGuards(t *testing.T) {
	ws := t.TempDir()

	// 1. buildFSAPI with readOnly=true removes write, commit, and revert bindings.
	res := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code:     `({ write: typeof fs.write, commit: typeof fs.commit, revert: typeof fs.revert })`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	for _, k := range []string{"write", "commit", "revert"} {
		if m[k] != "undefined" {
			t.Fatalf("expected fs.%s to be undefined in read-only mode, got %v", k, m[k])
		}
	}

	// 2. Direct handler guards in fsWrite, fsCommit, and fsRevert reject readOnly sandboxes.
	vm := goja.New()
	sb := &sandbox{readOnly: true}
	cases := []struct {
		name    string
		fn      func(*goja.Runtime, *sandbox, goja.FunctionCall) goja.Value
		wantErr string
	}{
		{name: "write", fn: fsWrite, wantErr: "fs.write is disabled in read-only mode (code_read)"},
		{name: "commit", fn: fsCommit, wantErr: "fs.commit is disabled in read-only mode (code_read)"},
		{name: "revert", fn: fsRevert, wantErr: "fs.revert is disabled in read-only mode (code_read)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				tc.fn(vm, sb, goja.FunctionCall{})
			}()
			if recovered == nil {
				t.Fatalf("expected panic for %s in read-only mode", tc.name)
			}
			if !strings.Contains(fmt.Sprint(recovered), tc.wantErr) {
				t.Fatalf("panic = %v, want substring %q", recovered, tc.wantErr)
			}
		})
	}
}

