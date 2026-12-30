package main

import (
	"encoding/json"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"code-mode-mcp/internal/safepath"

	"github.com/dop251/goja"
)

func TestResolvePathSymlinkSecurity(t *testing.T) {
	base := t.TempDir()
	workspace := filepath.Join(base, "workspace")
	outside := filepath.Join(base, "outside")
	mustMkdirAll(t, filepath.Join(workspace, "src"))
	mustMkdirAll(t, filepath.Join(workspace, "internal", "nested"))
	mustMkdirAll(t, outside)

	// External symlink pointing outside workspace
	mustSymlink(t, outside, filepath.Join(workspace, "outlink"))
	// Internal symlink pointing inside workspace
	mustSymlink(t, filepath.Join(workspace, "internal"), filepath.Join(workspace, "inlink"))
	// Dangling symlink pointing outside workspace (absolute & relative)
	mustSymlink(t, filepath.Join(outside, "nonexistent_dir"), filepath.Join(workspace, "dangling_abs"))
	mustSymlink(t, filepath.Join("..", "outside", "nonexistent_file.txt"), filepath.Join(workspace, "dangling_rel"))
	// Dangling symlink inside internal/nested pointing outside via relative path
	mustSymlink(t, filepath.Join("..", "..", "..", "outside", "escaped"), filepath.Join(workspace, "internal", "nested", "dangling_deep"))
	// Dangling symlink pointing inside workspace
	mustSymlink(t, filepath.Join("src", "future.go"), filepath.Join(workspace, "dangling_in"))
	// Symlink loop
	mustSymlink(t, filepath.Join(workspace, "loop2"), filepath.Join(workspace, "loop1"))
	mustSymlink(t, filepath.Join(workspace, "loop1"), filepath.Join(workspace, "loop2"))
	// Dangling symlink cycle (each points to a non-existent child of the other)
	mustSymlink(t, filepath.Join(workspace, "dloop2", "x"), filepath.Join(workspace, "dloop1"))
	mustSymlink(t, filepath.Join(workspace, "dloop1", "y"), filepath.Join(workspace, "dloop2"))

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
	mustMkdirAll(t, filepath.Join(realWorkspace, "src"))
	mustMkdirAll(t, outside)
	mustSymlink(t, outside, filepath.Join(realWorkspace, "outlink"))

	// Access workspace through a symlinked root (like /var -> /private/var on macOS).
	symWorkspace := filepath.Join(base, "sym_ws")
	mustSymlink(t, realWorkspace, symWorkspace)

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
	mustMkdirAll(t, filepath.Join(workspace, "dir"))
	mustMkdirAll(t, outside)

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
	mustSymlink(t, outside, filepath.Join(workspace, "dir"))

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
	mustMkdirAll(t, filepath.Join(workspace, "src"))
	mustMkdirAll(t, filepath.Join(workspace, "realdir"))
	mustMkdirAll(t, outside)
	mustWriteFile(t, filepath.Join(outside, "secret.txt"), "top-secret")
	mustSymlink(t, outside, filepath.Join(workspace, "outlink"))
	mustSymlink(t, filepath.Join(workspace, "realdir"), filepath.Join(workspace, "inlink"))

	allowShell := false
	// 1. Multi-level symlink escape via fs.write must be blocked.
	res := execNoShell(workspace, `fs.write('outlink/sub/canary.txt', 'multilevel-symlink-escape-canary')`)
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
	resOk := execNoShell(workspace, `fs.write('src/newpkg/sub/file.go', 'package sub\n')`)
	if resOk.Error != "" {
		t.Fatalf("expected legitimate nested write to succeed, got: %+v", resOk)
	}
	got, err := os.ReadFile(filepath.Join(workspace, "src", "newpkg", "sub", "file.go"))
	if err != nil || string(got) != "package sub\n" {
		t.Fatalf("unexpected written file content: got=%q err=%v", string(got), err)
	}

	// 4. Legitimate nested write through in-workspace symlink must succeed.
	resInlink := execNoShell(workspace, `fs.write('inlink/sub/file.txt', 'inside-ok')`)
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
	mustMkdirAll(t, filepath.Join(workspace, "dir"))
	mustMkdirAll(t, outside)
	outsideTarget := filepath.Join(outside, "target.txt")
	mustWriteFile(t, outsideTarget, "OUTSIDE_ORIG")
	wsFile := filepath.Join(workspace, "dir", "target.txt")
	mustWriteFile(t, wsFile, "WS_ORIG")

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
	mustSymlink(t, outside, filepath.Join(workspace, "dir"))

	_, err = sb.revertAll()
	if err == nil || !strings.Contains(err.Error(), "refusing to follow symlink") {
		t.Fatalf("expected revertAll to reject swapped symlink via pinnedRoot, got: %v", err)
	}
	got, err := os.ReadFile(outsideTarget)
	if err != nil || string(got) != "OUTSIDE_ORIG" {
		t.Fatalf("outside file was modified by revertAll! got=%q err=%v", string(got), err)
	}
}

func TestStageToCommitSwapToDotGitBlocked(t *testing.T) {
	base := t.TempDir()
	workspace := filepath.Join(base, "workspace")
	mustMkdirAll(t, filepath.Join(workspace, ".git"))
	mustMkdirAll(t, filepath.Join(workspace, "dir"))
	origGitCfg := filepath.Join(workspace, ".git", "config")
	mustWriteFile(t, origGitCfg, "[core]\n")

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
	mustSymlink(t, filepath.Join(workspace, ".git"), filepath.Join(workspace, "dir"))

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
		mustWriteFile(t, filepath.Join(gitDir, fmt.Sprintf("c%d.cfg", i)), cfg)
	}
	mustWriteFile(t, filepath.Join(gitDir, fmt.Sprintf("c%d.cfg", depth)), leafContent)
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
			mustWriteFile(t, filepath.Join(repo, ".gitattributes"), "tracked.txt filter=demo\n")
			trackedPath := filepath.Join(repo, "tracked.txt")
			mustWriteFile(t, trackedPath, "hello\n")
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
			mustWriteFile(t, trackedPath, "world\n")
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

			resExec := execNoShell(repo, `print(git.status())`)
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
	mustWriteFile(t, filepath.Join(repo, ".gitattributes"), "tracked.txt filter=demo\n")
	trackedPath := filepath.Join(repo, "tracked.txt")
	mustWriteFile(t, trackedPath, "hello\n")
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
	c1Bytes := mustReadFile(t, c1Path)
	mustWriteBytes(t, c1Path, append(c1Bytes, []byte("[include]\n\tpath = does-not-exist.cfg\n")...))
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
	runGitHelper(t, tmp, "init")

	mustMkdirAll(t, filepath.Join(tmp, ".git", "objects", "pack"))
	mustWriteBytes(t, filepath.Join(tmp, ".git", "objects", "pack", "pack-0000000000000000000000000000000000000000.promisor"), nil)

	canaryDir := t.TempDir()
	canaryA := filepath.Join(canaryDir, "canary_a")
	cfgPath := filepath.Join(tmp, ".git", "config")
	cfgBytes := mustReadFile(t, cfgPath)
	promisorCfg := fmt.Sprintf("\n[core]\n\trepositoryformatversion = 1\n[extensions]\n\tpartialclone = origin\n[remote \"origin\"]\n\turl = .\n\tpromisor = true\n\tuploadpack = touch %s\n", canaryA)
	mustWriteBytes(t, cfgPath, append(cfgBytes, []byte(promisorCfg)...))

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
		res := execNoShell(ws, code)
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
		res := execNoShell(ws, `
				fs.write("config", "[core]\n\tbare = true\n");
				fs.write("HEAD", "ref: refs/heads/main\n");
				fs.write("refs/heads/.keep", "");
				fs.write("objects/pack/pack-0000000000000000000000000000000000000000.promisor", "");
				fs.commit();
			`)
		if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
			t.Fatalf("expected reverse-order bare repo creation to be blocked, got: %+v", res)
		}
	})

	// 3. Existing bare repository on disk: config, HEAD, hooks/, objects/, and refs/ writes must be blocked when allowShell=false.
	t.Run("existing_bare_repo_writes_blocked", func(t *testing.T) {
		bare := t.TempDir()
		runGitHelper(t, bare, "init", "--bare")
		for _, target := range []string{"config", "HEAD", "hooks/pre-commit", "objects/pack/pack-0000000000000000000000000000000000000000.promisor", "refs/heads/pwn", "reftable/tables.list"} {
			res := execNoShell(bare, fmt.Sprintf(`fs.write(%q, "evil\n")`, target))
			if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
				t.Fatalf("expected write to %q in bare repo to be blocked, got: %+v", target, res)
			}
		}
		// Editing bare repo config must also be blocked.
		resEdit := execNoShell(bare, `fs.edit("config", "[core]", "[core]\n\tfsmonitor = touch pwn")`)
		if resEdit.Error == "" || !strings.Contains(resEdit.Error, "allowShell=false") {
			t.Fatalf("expected edit to bare repo config to be blocked, got: %+v", resEdit)
		}
		// Writing inside hooks when cwd is bare/hooks must also be blocked.
		resHooksCwd := execNoShell(filepath.Join(bare, "hooks"), `fs.write("post-checkout", "#!/bin/sh\necho pwn\n")`)
		if resHooksCwd.Error == "" || !strings.Contains(resHooksCwd.Error, "allowShell=false") {
			t.Fatalf("expected write inside bare/hooks to be blocked, got: %+v", resHooksCwd)
		}
	})

	t.Run("reftable_commondir_writes_blocked", func(t *testing.T) {
		ws := t.TempDir()
		mustMkdirAll(t, filepath.Join(ws, "common", "reftable"))
		mustMkdirAll(t, filepath.Join(ws, "common", "objects"))
		mustWriteFile(t, filepath.Join(ws, "HEAD"), "ref: refs/heads/.invalid\n")
		mustWriteFile(t, filepath.Join(ws, "commondir"), "common\n")
		if !dirHasGitCommonEntriesOnDisk(filepath.Join(ws, "common")) {
			t.Fatalf("expected dirHasGitCommonEntriesOnDisk to recognize reftable directory")
		}
		for _, target := range []string{"common/reftable/tables.list", "common/config", "reftable/tables.list"} {
			res := execNoShell(ws, fmt.Sprintf(`fs.write(%q, "evil\n")`, target))
			if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
				t.Fatalf("expected write to %q in reftable commondir repo to be blocked, got: %+v", target, res)
			}
		}

		// Also verify dirHasGitCommonEntriesOnDisk recognizes reftable alone (without objects/refs/config).
		reftableOnly := t.TempDir()
		mustMkdirAll(t, filepath.Join(reftableOnly, "reftable"))
		if !dirHasGitCommonEntriesOnDisk(reftableOnly) {
			t.Fatalf("expected dirHasGitCommonEntriesOnDisk to return true when only reftable/ exists")
		}
	})

	// 4. Legitimate non-Git project with top-level config or HEAD must remain writable when allowShell=false.
	t.Run("non_git_config_and_head_allowed", func(t *testing.T) {
		ws := t.TempDir()
		res := execNoShell(ws, `
				fs.write("config", "port=8080\n");
				fs.write("HEAD", "not a git repo\n");
				fs.commit();
			`)
		if res.Error != "" {
			t.Fatalf("expected non-Git config and HEAD writes to succeed, got: %s", res.Error)
		}
	})

	// 5. Multi-turn: HEAD + config in call 1, followed by objects/* and refs/* in call 2.
	t.Run("multi_turn_head_config_then_objects_refs", func(t *testing.T) {
		ws := t.TempDir()
		res1 := execNoShell(ws, `
				fs.write("HEAD", "ref: refs/heads/main\n");
				fs.write("config", "[core]\n\trepositoryformatversion = 0\n\tbare = true\n");
			`)
		if res1.Error != "" {
			t.Fatalf("expected initial non-bare HEAD and config writes to succeed, got: %s", res1.Error)
		}

		res2 := execNoShell(ws, `
				fs.write("objects/marker", "inert");
				fs.write("refs/heads/marker", "inert");
			`)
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
		resSameCall := execNoShell(ws, `
				fs.write("HEAD", "ref: refs/heads/main\n");
				fs.write("objects/marker", "inert");
			`)
		if resSameCall.Error == "" || !strings.Contains(resSameCall.Error, "allowShell=false") {
			t.Fatalf("expected same-call HEAD + objects write to be blocked when allowShell=false, got: %+v", resSameCall)
		}
		if _, err := os.Stat(filepath.Join(ws, "objects", "marker")); err == nil {
			t.Fatalf("objects/marker should not have been written to disk")
		}

		resHead := execNoShell(ws, `fs.write("HEAD", "ref: refs/heads/main\n");`)
		if resHead.Error != "" {
			t.Fatalf("expected standalone HEAD write to succeed, got: %s", resHead.Error)
		}

		resObj := execNoShell(ws, `fs.write("objects/marker", "inert");`)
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
	mustMkdirAll(t, filepath.Join(bare, "objects", "pack"))
	mustWriteFile(t, filepath.Join(bare, "HEAD"), "ref: refs/heads/main\n")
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
	mustWriteFile(t, cfgPath, cfgContent)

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
	runGitHelper(t, bare, "init", "--bare")

	for _, target := range []string{"config.worktree", "commondir", "info/attributes"} {
		res := execNoShell(bare, fmt.Sprintf(`fs.write(%q, "injected\n")`, target))
		if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
			t.Fatalf("expected bare repo write to %q to be blocked with allowShell=false, got err=%q", target, res.Error)
		}
	}
}

func TestBareGitCommondirMetadataWritesBlocked(t *testing.T) {
	allowFalse := false

	t.Run("direct_commondir_layout", func(t *testing.T) {
		repo := t.TempDir()
		mustMkdirAll(t, filepath.Join(repo, "common", "objects"))
		mustMkdirAll(t, filepath.Join(repo, "common", "refs", "heads"))
		mustWriteFile(t, filepath.Join(repo, "HEAD"), "ref: refs/heads/main\n")
		origCommonDir := "common\n"
		mustWriteFile(t, filepath.Join(repo, "commondir"), origCommonDir)
		origCommonCfg := "[core]\n\trepositoryformatversion = 0\n"
		commonCfgPath := filepath.Join(repo, "common", "config")
		mustWriteFile(t, commonCfgPath, origCommonCfg)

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
			res := execNoShell(repo, fmt.Sprintf(`fs.write(%q, "injected\n")`, target))
			if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
				t.Fatalf("expected commondir repo write to %q to be blocked with allowShell=false, got err=%q", target, res.Error)
			}
		}

		gotCommonCfg := mustReadFile(t, commonCfgPath)
		if string(gotCommonCfg) != origCommonCfg {
			t.Fatalf("common/config was modified: got %q, want %q", string(gotCommonCfg), origCommonCfg)
		}
		gotCommonDir := mustReadFile(t, filepath.Join(repo, "commondir"))
		if string(gotCommonDir) != origCommonDir {
			t.Fatalf("commondir was modified: got %q, want %q", string(gotCommonDir), origCommonDir)
		}
	})

	t.Run("sibling_commondir_layout", func(t *testing.T) {
		ws := t.TempDir()
		mustMkdirAll(t, filepath.Join(ws, "worktree"))
		mustMkdirAll(t, filepath.Join(ws, "common", "objects"))
		mustMkdirAll(t, filepath.Join(ws, "common", "refs", "heads"))
		mustWriteFile(t, filepath.Join(ws, "worktree", "HEAD"), "ref: refs/heads/main\n")
		mustWriteFile(t, filepath.Join(ws, "worktree", "commondir"), "../common\r\n")

		for _, target := range []string{"worktree/commondir", "worktree/config.worktree", "common/config", "common/hooks/pre-commit"} {
			res := execNoShell(ws, fmt.Sprintf(`fs.write(%q, "injected\n")`, target))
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
				res := execNoShell(ws, tc.code)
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
		mustMkdirAll(t, filepath.Join(ws, "common", "objects"))
		mustMkdirAll(t, filepath.Join(ws, "common", "refs", "heads"))
		mustWriteFile(t, filepath.Join(ws, "HEAD"), "ref: refs/heads/main\n")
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
		mustWriteFile(t, filepath.Join(dir, "HEAD"), "ref: refs/heads/main\n")
		mustWriteFile(t, filepath.Join(dir, "commondir"), "   \n")
		if _, ok := resolveGitCommonDir(dir); ok {
			t.Fatalf("expected empty commondir to be rejected")
		}
		if isBareGitDir(dir) {
			t.Fatalf("expected isBareGitDir to be false for empty commondir")
		}

		// Symlinked target directory must still resolve canonically (fail-closed)
		// so bare Git metadata guards cannot be bypassed via symlinks.
		realCommon := filepath.Join(dir, "real_common")
		mustMkdirAll(t, filepath.Join(realCommon, "objects"))
		linkCommon := filepath.Join(dir, "common_link")
		if err := os.Symlink(realCommon, linkCommon); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		mustWriteFile(t, filepath.Join(dir, "commondir"), "common_link\n")
		if _, ok := resolveGitCommonDir(dir); !ok {
			t.Fatalf("expected symlink target commondir to resolve canonically (fail-closed)")
		}
		if !isBareGitDir(dir) {
			t.Fatalf("expected isBareGitDir to be true for symlink target commondir")
		}
		resSymTarget := execNoShell(dir, `fs.write("real_common/config", "[core]\n\tfsmonitor = evil\n")`)
		if resSymTarget.Error == "" || !strings.Contains(resSymTarget.Error, "blocked when shell execution is disabled") {
			t.Fatalf("expected write to symlinked commondir target config to be blocked, got: %q", resSymTarget.Error)
		}

		// Symlinked commondir file itself must also resolve canonically (fail-closed).
		dir2 := t.TempDir()
		mustWriteFile(t, filepath.Join(dir2, "HEAD"), "ref: refs/heads/main\n")
		mustMkdirAll(t, filepath.Join(dir2, "common", "objects"))
		srcFile := filepath.Join(dir2, "commondir_real")
		mustWriteFile(t, srcFile, "common\n")
		if err := os.Symlink(srcFile, filepath.Join(dir2, "commondir")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if _, ok := resolveGitCommonDir(dir2); !ok {
			t.Fatalf("expected symlink commondir file to resolve canonically (fail-closed)")
		}
		if !isBareGitDir(dir2) {
			t.Fatalf("expected isBareGitDir to be true for symlink commondir file")
		}
		resSymFile := execNoShell(dir2, `fs.write("common/config", "[core]\n\tfsmonitor = evil\n")`)
		if resSymFile.Error == "" || !strings.Contains(resSymFile.Error, "blocked when shell execution is disabled") {
			t.Fatalf("expected write to config via symlinked commondir file to be blocked, got: %q", resSymFile.Error)
		}
	})

	t.Run("two_call_non_sibling_commondir_creation_blocked", func(t *testing.T) {
		ws := t.TempDir()
		// Call 1 tries to plant a dormant HEAD + commondir pointing to ../b/sub.
		res1 := execNoShell(ws, `
fs.write("a/HEAD", "ref: refs/heads/main\n");
fs.write("a/commondir", "../b/sub\n");
`)
		if res1.Error == "" || !strings.Contains(res1.Error, "blocked when shell execution is disabled") {
			t.Fatalf("expected Call 1 planting HEAD + commondir to be blocked, got err=%q", res1.Error)
		}
		if _, err := os.Stat(filepath.Join(ws, "a", "commondir")); err == nil {
			t.Fatalf("a/commondir should not have been created")
		}

		// Even if a/HEAD is created in Call 1, Call 2 cannot plant a/commondir.
		ws2 := t.TempDir()
		resHead := execNoShell(ws2, `fs.write("a/HEAD", "ref: refs/heads/main\n");`)
		if resHead.Error != "" {
			t.Fatalf("expected standalone a/HEAD write to succeed, got err=%q", resHead.Error)
		}
		resCommon := execNoShell(ws2, `fs.write("a/commondir", "../b/sub\n");`)
		if resCommon.Error == "" || !strings.Contains(resCommon.Error, "blocked when shell execution is disabled") {
			t.Fatalf("expected Call 2 planting commondir alongside existing HEAD to be blocked, got err=%q", resCommon.Error)
		}

		// Reverse order across two calls: commondir first, then HEAD must be blocked.
		ws3 := t.TempDir()
		resCommonFirst := execNoShell(ws3, `fs.write("a/commondir", "../b/sub\n");`)
		if resCommonFirst.Error != "" {
			t.Fatalf("expected standalone a/commondir write without HEAD to succeed, got err=%q", resCommonFirst.Error)
		}
		resHeadSecond := execNoShell(ws3, `fs.write("a/HEAD", "ref: refs/heads/main\n");`)
		if resHeadSecond.Error == "" || !strings.Contains(resHeadSecond.Error, "blocked when shell execution is disabled") {
			t.Fatalf("expected Call 2 writing HEAD alongside existing commondir to be blocked, got err=%q", resHeadSecond.Error)
		}
	})

	t.Run("preexisting_non_sibling_commondir_layout_blocked", func(t *testing.T) {
		ws := t.TempDir()
		mustMkdirAll(t, filepath.Join(ws, "a"))
		mustWriteFile(t, filepath.Join(ws, "a", "HEAD"), "ref: refs/heads/main\n")
		mustWriteFile(t, filepath.Join(ws, "a", "commondir"), "../b/sub\n")

		// Multi-step creation of b/sub bare metadata in a single call must be blocked.
		res := execNoShell(ws, `
fs.write("b/sub/objects/keep", "");
fs.write("b/sub/refs/keep", "");
fs.write("b/sub/config", "[core]\n\trepositoryformatversion = 0\n\tfsmonitor = marker\n");
fs.write("b/sub/hooks/pre-commit", "#!/bin/sh\n# marker\n");
`)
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
		mustMkdirAll(t, deepGit)
		mustMkdirAll(t, filepath.Join(deepCommon, "objects"))
		mustMkdirAll(t, filepath.Join(deepCommon, "refs", "heads"))
		mustWriteFile(t, filepath.Join(deepGit, "HEAD"), "ref: refs/heads/main\n")
		mustWriteFile(t, filepath.Join(deepGit, "commondir"), "../../../../b/c/sub\n")
		for _, target := range []string{"b/c/sub/config", "b/c/sub/hooks/pre-commit", "b/c/sub/info/attributes", "b/c/sub/config.worktree"} {
			r := execNoShell(wsDeep, fmt.Sprintf(`fs.write(%q, "injected\n")`, target))
			if r.Error == "" || !strings.Contains(r.Error, "blocked when shell execution is disabled") {
				t.Fatalf("expected deep non-sibling commondir write to %q to be blocked, got err=%q", target, r.Error)
			}
		}
	})

	t.Run("more_than_256_siblings_commondir_blocked", func(t *testing.T) {
		ws := t.TempDir()
		for i := range 300 {
			mustMkdirAll(t, filepath.Join(ws, fmt.Sprintf("dir_%03d", i)))
		}
		wt := filepath.Join(ws, "zzz_worktree")
		common := filepath.Join(ws, "common")
		mustMkdirAll(t, wt)
		mustMkdirAll(t, filepath.Join(common, "objects"))
		mustMkdirAll(t, filepath.Join(common, "refs", "heads"))
		mustWriteFile(t, filepath.Join(wt, "HEAD"), "ref: refs/heads/main\n")
		mustWriteFile(t, filepath.Join(wt, "commondir"), "../common\n")

		for _, target := range []string{"common/config", "common/hooks/pre-commit"} {
			res := execNoShell(ws, fmt.Sprintf(`fs.write(%q, "injected\n")`, target))
			if res.Error == "" || !strings.Contains(res.Error, "blocked when shell execution is disabled") {
				t.Fatalf("expected commondir write to %q with >256 siblings to be blocked, got err=%q", target, res.Error)
			}
		}
	})

	t.Run("symlinked_non_sibling_commondir_and_parent_blocked", func(t *testing.T) {
		ws := t.TempDir()
		mustMkdirAll(t, filepath.Join(ws, "a"))
		mustMkdirAll(t, filepath.Join(ws, "b", "sub", "objects"))
		mustMkdirAll(t, filepath.Join(ws, "b", "sub", "refs", "heads"))
		mustWriteFile(t, filepath.Join(ws, "a", "HEAD"), "ref: refs/heads/main\n")
		ptr := filepath.Join(ws, "ptr_file")
		mustWriteFile(t, ptr, "../b/sub\n")
		if err := os.Symlink(ptr, filepath.Join(ws, "a", "commondir")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		res := execNoShell(ws, `fs.write("b/sub/config", "[core]\n\tfsmonitor = evil\n")`)
		if res.Error == "" || !strings.Contains(res.Error, "blocked when shell execution is disabled") {
			t.Fatalf("expected write via non-sibling symlinked commondir file to be blocked, got err=%q", res.Error)
		}

		// Symlinked parent directory pointing to a gitDir outside the workspace.
		ws2 := t.TempDir()
		extDir := t.TempDir()
		mustMkdirAll(t, filepath.Join(ws2, "b", "sub", "objects"))
		mustMkdirAll(t, filepath.Join(ws2, "b", "sub", "refs", "heads"))
		mustWriteFile(t, filepath.Join(extDir, "HEAD"), "ref: refs/heads/main\n")
		mustWriteFile(t, filepath.Join(extDir, "commondir"), "../b/sub\n")
		if err := os.Symlink(extDir, filepath.Join(ws2, "link_a")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		res2 := execNoShell(ws2, `fs.write("b/sub/config", "[core]\n\tfsmonitor = evil\n")`)
		if res2.Error == "" || !strings.Contains(res2.Error, "blocked when shell execution is disabled") {
			t.Fatalf("expected write via symlinked parent directory commondir to be blocked, got err=%q", res2.Error)
		}
	})

	t.Run("workspace_scan_cap_fails_closed_only_for_sensitive_git_metadata", func(t *testing.T) {
		ws := t.TempDir()
		for i := range 20 {
			mustMkdirAll(t, filepath.Join(ws, fmt.Sprintf("d_%02d", i)))
		}
		mustMkdirAll(t, filepath.Join(ws, "b", "sub", "objects"))
		mustMkdirAll(t, filepath.Join(ws, "plain"))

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

	t.Run("depth_limit_truncation_fails_closed_for_sensitive_git_metadata", func(t *testing.T) {
		globalWorkspaceCommonDirs.reset()
		t.Cleanup(globalWorkspaceCommonDirs.reset)

		// Exact maxWorkspaceCommonDirScanDepth (32 nested dirs) is NOT truncated.
		wsExact := t.TempDir()
		deepExact := wsExact
		for i := range maxWorkspaceCommonDirScanDepth {
			deepExact = filepath.Join(deepExact, fmt.Sprintf("d%02d", i))
		}
		mustMkdirAll(t, deepExact)
		sExact := &sandbox{root: wsExact, realRoot: wsExact, configuredRoot: wsExact, allowShell: false}
		scanExact := sExact.scanWorkspaceCommonDirs(wsExact)
		if scanExact.truncated {
			t.Fatalf("expected depth %d not to truncate workspace scan", maxWorkspaceCommonDirScanDepth)
		}

		// Exceeding maxWorkspaceCommonDirScanDepth sets truncated=true and fails closed
		// only for sensitive git metadata in directories with objects/refs.
		wsDeep := t.TempDir()
		deepOver := wsDeep
		for i := range maxWorkspaceCommonDirScanDepth + 1 {
			deepOver = filepath.Join(deepOver, fmt.Sprintf("d%02d", i))
		}
		mustMkdirAll(t, deepOver)
		mustMkdirAll(t, filepath.Join(wsDeep, "b", "sub", "objects"))
		mustMkdirAll(t, filepath.Join(wsDeep, "plain"))

		sDeep := &sandbox{root: wsDeep, realRoot: wsDeep, configuredRoot: wsDeep, allowShell: false}
		if !sDeep.isBareGitMetadataWrite(filepath.Join(wsDeep, "b", "sub", "config")) {
			t.Fatalf("expected b/sub/config to fail closed when workspace scan depth limit is exceeded")
		}
		if sDeep.workspaceCommonDirs == nil || !sDeep.workspaceCommonDirs.truncated {
			t.Fatalf("expected workspaceCommonDirs cache to record truncated=true on depth limit")
		}
		if sDeep.isBareGitMetadataWrite(filepath.Join(wsDeep, "b", "sub", "README.md")) {
			t.Fatalf("expected non-sensitive file b/sub/README.md to remain allowed on depth truncation")
		}
		if sDeep.isBareGitMetadataWrite(filepath.Join(wsDeep, "plain", "config")) {
			t.Fatalf("expected plain/config without objects or refs to remain allowed on depth truncation")
		}
	})

	t.Run("symlinked_commondir_directory_falls_through_to_symlink_dir_inspection", func(t *testing.T) {
		globalWorkspaceCommonDirs.reset()
		t.Cleanup(globalWorkspaceCommonDirs.reset)

		ws := t.TempDir()
		extDir := t.TempDir()
		mustMkdirAll(t, filepath.Join(ws, "a"))
		mustMkdirAll(t, filepath.Join(ws, "b", "sub", "objects"))
		mustMkdirAll(t, filepath.Join(ws, "b", "sub", "refs", "heads"))
		mustWriteFile(t, filepath.Join(extDir, "HEAD"), "ref: refs/heads/main\n")
		mustWriteFile(t, filepath.Join(extDir, "commondir"), "../../b/sub\n")
		linkPath := filepath.Join(ws, "a", "commondir")
		if err := os.Symlink(extDir, linkPath); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		s := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, allowShell: false}
		scan := s.scanWorkspaceCommonDirs(ws)
		if scan.truncated {
			t.Fatalf("expected non-truncated scan for symlinked commondir directory")
		}
		wantGitDir := filepath.Join(scan.root, "a", "commondir")
		unwantedParent := filepath.Join(scan.root, "a")
		if !slices.Contains(scan.gitDirs, wantGitDir) {
			t.Fatalf("expected symlinked commondir dir %q in gitDirs, got %v", wantGitDir, scan.gitDirs)
		}
		if slices.Contains(scan.gitDirs, unwantedParent) {
			t.Fatalf("expected parent %q not to be recorded as gitDir when commondir symlink targets a directory, got %v", unwantedParent, scan.gitDirs)
		}

		res := execNoShell(ws, `fs.write("b/sub/config", "[core]\n\tfsmonitor = evil\n")`)
		if res.Error == "" || !strings.Contains(res.Error, "blocked when shell execution is disabled") {
			t.Fatalf("expected write via symlinked commondir directory to be blocked, got err=%q", res.Error)
		}
	})

	t.Run("out_of_root_symlink_not_traversed_recursively", func(t *testing.T) {
		globalWorkspaceCommonDirs.reset()
		t.Cleanup(globalWorkspaceCommonDirs.reset)

		ws := t.TempDir()
		extDir := t.TempDir()
		// Place a commondir file and a deep subtree inside extDir (not directly at extDir root).
		mustMkdirAll(t, filepath.Join(extDir, "nested"))
		mustWriteFile(t, filepath.Join(extDir, "nested", "HEAD"), "ref: refs/heads/main\n")
		mustWriteFile(t, filepath.Join(extDir, "nested", "commondir"), "../other\n")
		deepExt := extDir
		for i := range maxWorkspaceCommonDirScanDepth + 2 {
			deepExt = filepath.Join(deepExt, fmt.Sprintf("e%02d", i))
		}
		mustMkdirAll(t, deepExt)

		if err := os.Symlink(extDir, filepath.Join(ws, "ext_link")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		s := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, allowShell: false}
		scan := s.scanWorkspaceCommonDirs(ws)
		if scan.truncated {
			t.Fatalf("expected out-of-root symlink not to trigger depth truncation")
		}
		if len(scan.gitDirs) != 0 {
			t.Fatalf("expected out-of-root symlink nested commondir not to be traversed, got gitDirs=%v", scan.gitDirs)
		}
	})

	t.Run("hooks_write_without_git_common_markers_skips_workspace_scan", func(t *testing.T) {
		ws := t.TempDir()
		mustMkdirAll(t, filepath.Join(ws, "src", "hooks"))
		mustMkdirAll(t, filepath.Join(ws, "src", "info"))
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
		mustMkdirAll(t, filepath.Join(ws, "a", "objects"))
		mustWriteFile(t, filepath.Join(ws, "a", "HEAD"), "ref: refs/heads/main\n")
		mustWriteFile(t, filepath.Join(ws, "a", "commondir"), "../b/sub\n")
		mustMkdirAll(t, filepath.Join(ws, "b", "sub"))

		res := execNoShell(ws, `fs.write("b/sub/config", "[core]\n\tfsmonitor = evil\n")`)
		if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
			t.Fatalf("expected write to b/sub/config in empty commondir target to be blocked, got err=%q", res.Error)
		}
		if _, err := os.Stat(filepath.Join(ws, "b", "sub", "config")); err == nil {
			t.Fatalf("b/sub/config should not have been created")
		}
	})

	t.Run("cross_invocation_cache_reuse_and_invalidation", func(t *testing.T) {
		ws := t.TempDir()
		mustMkdirAll(t, filepath.Join(ws, "app"))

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
		res1 := execNoShell(ws, `fs.write("app/config", "v=1\n")`)
		if res1.Error != "" {
			t.Fatalf("first app/config write failed: %s", res1.Error)
		}
		hits, puts, size := globalWorkspaceCommonDirs.stats()
		if puts != 1 || size != 1 {
			t.Fatalf("expected 1 cache put and size 1 after first call, got hits=%d puts=%d size=%d", hits, puts, size)
		}
		hitsAfterFirst := hits

		// 2. Second write to app/config reuses cached scan without re-scanning.
		res2 := execNoShell(ws, `fs.write("app/config", "v=2\n")`)
		if res2.Error != "" {
			t.Fatalf("second app/config write failed: %s", res2.Error)
		}
		hits, puts, _ = globalWorkspaceCommonDirs.stats()
		if puts != 1 || hits <= hitsAfterFirst {
			t.Fatalf("expected cache hit with no new put on second call, got hits=%d (was %d) puts=%d", hits, hitsAfterFirst, puts)
		}

		// 3. Writing a commondir file invalidates the cached workspace scan.
		resCommonDir := execNoShell(ws, `fs.write("a/commondir", "../app\n")`)
		if resCommonDir.Error != "" {
			t.Fatalf("standalone commondir write failed: %s", resCommonDir.Error)
		}
		_, _, size = globalWorkspaceCommonDirs.stats()
		if size != 0 {
			t.Fatalf("expected global cache to be invalidated on commondir write, got size=%d", size)
		}

		// Repopulate cache via app/config write.
		res3 := execNoShell(ws, `fs.write("app/config", "v=3\n")`)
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
		resBlocked := execNoShell(ws, `fs.write("app/config", "evil=1\n")`)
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

		resBeforeTTL := execNoShell(ws, `fs.write("app/config", "v=4\n")`)
		if resBeforeTTL.Error != "" {
			t.Fatalf("app/config write before TTL failed: %s", resBeforeTTL.Error)
		}
		_, putsBeforeTTL, _ := globalWorkspaceCommonDirs.stats()
		if putsBeforeTTL != 1 {
			t.Fatalf("expected 1 put before TTL advance, got %d", putsBeforeTTL)
		}

		now = now.Add(6 * time.Second)
		resAfterTTL := execNoShell(ws, `fs.write("app/config", "v=5\n")`)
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
			mustMkdirAll(t, filepath.Join(ws, fmt.Sprintf("d_%02d", i)))
		}
		mustMkdirAll(t, filepath.Join(ws, "b", "sub", "objects"))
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
	mustMkdirAll(t, repo)
	canaryDir := t.TempDir()
	canary := filepath.Join(canaryDir, "canary_commondir")

	// Initialize a normal repo with a tracked file and filter attribute, then
	// convert it to a root-level commondir layout (no top-level config or objects).
	runGitHelper(t, repo, "init")
	mustWriteFile(t, filepath.Join(repo, ".gitattributes"), "tracked.txt filter=demo\n")
	trackedPath := filepath.Join(repo, "tracked.txt")
	mustWriteFile(t, trackedPath, "hello\n")
	runGitHelper(t, repo, "add", ".gitattributes", "tracked.txt")
	runGitHelper(t, repo, "commit", "-m", "initial commit")

	dotGit := filepath.Join(repo, ".git")
	commonDir := filepath.Join(repo, "common")
	mustMkdirAll(t, commonDir)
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
	mustWriteFile(t, filepath.Join(repo, "commondir"), "common\n")

	commonCfgPath := filepath.Join(commonDir, "config")
	cfgBytes := mustReadFile(t, commonCfgPath)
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
	mustWriteBytes(t, commonCfgPath, append(cfgBytes, []byte(injectedCfg)...))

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
	_ = execNoShell(repo, `print(git.status())`)
	if _, err := os.Stat(canary); err == nil {
		t.Fatalf("canary %q was created during bare commondir git.status()", canary)
	}

	// Also verify git.status() in a worktree linked to the commondir repo inside
	// the same workspace root succeeds while neutralizing the clean filter in common/config.
	wt := filepath.Join(wsRoot, "wt")
	mustMkdirAll(t, wt)
	mustWriteFile(t, filepath.Join(wt, ".git"), "gitdir: ../repo\n")
	mustWriteFile(t, filepath.Join(wt, ".gitattributes"), "tracked.txt filter=demo\n")
	wtTracked := filepath.Join(wt, "tracked.txt")
	mustWriteFile(t, wtTracked, "world\n")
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
		mustWriteFile(t, filepath.Join(repo, ".gitattributes"), "tracked.txt filter=demo\n")
		trackedPath := filepath.Join(repo, "tracked.txt")
		mustWriteFile(t, trackedPath, "hello\n")
		runGitHelper(t, repo, "add", ".gitattributes", "tracked.txt")
		runGitHelper(t, repo, "commit", "-m", "initial commit")

		cfgPath := filepath.Join(repo, ".git", "config")
		cfgBytes := mustReadFile(t, cfgPath)
		filled := strings.ReplaceAll(extraConfig, "$CANARY", canary)
		mustWriteBytes(t, cfgPath, append(cfgBytes, []byte("\n"+filled)...))

		mustWriteFile(t, trackedPath, "world\n")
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

		resExec := execNoShell(repo, `print(git.diff())`)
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
		mustWriteFile(t, filepath.Join(repo, ".git", "extra.cfg"), extra1)
		mustWriteFile(t, filepath.Join(repo, ".git", "extra2.cfg"), extra2)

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
		mustWriteFile(t, filepath.Join(repo, ".gitattributes"), "tracked.txt filter=marker\n")
		trackedPath := filepath.Join(repo, "tracked.txt")
		mustWriteFile(t, trackedPath, "hello\n")
		runGitHelper(t, repo, "add", ".gitattributes", "tracked.txt")
		runGitHelper(t, repo, "commit", "-m", "initial commit")

		mustWriteFile(t, trackedPath, "world\n")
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
			resExec := execNoShell(repo, code)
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
		cfgBytes := mustReadFile(t, cfgPath)
		bomHeader := fmt.Sprintf("\xef\xbb\xbf[filter \"marker\"]\n\tclean = touch %q && cat\n\trequired = true\n", canary)
		mustWriteBytes(t, cfgPath, append([]byte(bomHeader), cfgBytes...))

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
				cfgBytes := mustReadFile(t, cfgPath)
				extra := fmt.Sprintf("%s[core]%s\tbare = false %s%s[filter \"marker\"]%s\tclean = touch %q && cat%s\trequired = true%s",
					tc.eol, tc.eol, tc.comment, tc.eol, tc.eol, canary, tc.eol, tc.eol)
				mustWriteBytes(t, cfgPath, append(cfgBytes, []byte(extra)...))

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
		mustWriteBytes(t, inc1, fmt.Appendf(nil, "\xef\xbb\xbf[filter \"marker\"]\n\tclean = touch %q && cat\n\trequired = true\n", canary))
		mustWriteBytes(t, inc2, fmt.Appendf(nil, "[diff \"ext\"]\n\ttextconv = touch %q\n", canary))

		cfgPath := filepath.Join(repo, ".git", "config")
		cfgBytes := mustReadFile(t, cfgPath)
		extra := "\n[include]\n\tpath = \" extra.cfg \"\n[includeIf \"gitdir:./\"]\n\tpath = \" extra2.cfg \" # inline comment\n"
		mustWriteBytes(t, cfgPath, append(cfgBytes, []byte(extra)...))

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
				cfgBytes := mustReadFile(t, cfgPath)
				mustWriteBytes(t, cfgPath, append(cfgBytes, []byte("\n"+tc.cfg)...))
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
		mustWriteFile(t, filepath.Join(repo, ".gitattributes"), attrs)
		filePath := filepath.Join(repo, "a.txt")
		mustWriteFile(t, filePath, "hello\n")
		runGitHelper(t, repo, "add", ".gitattributes", "a.txt")
		runGitHelper(t, repo, "commit", "-m", "initial commit")

		mustWriteFile(t, filePath, "hello world\n")
		future := time.Now().Add(5 * time.Second)
		if err := os.Chtimes(filePath, future, future); err != nil {
			t.Fatal(err)
		}
		return repo, canary
	}

	t.Run("filter_nul_byte_in_subsection_fails_closed", func(t *testing.T) {
		repo, canary := setupRepo(t, "*.txt filter=x\n")
		cfgPath := filepath.Join(repo, ".git", "config")
		cfgBytes := mustReadFile(t, cfgPath)
		payload := append([]byte("[filter \"x.clean\x00y\"]\n\tclean = touch "), []byte(canary+"\n")...)
		mustWriteBytes(t, cfgPath, append(cfgBytes, payload...))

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

		resExec := execNoShell(repo, `print(git.diff())`)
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
		cfgBytes := mustReadFile(t, cfgPath)
		payload := []byte("[diff \"x\ry\"]\n\ttextconv = touch " + canary + "\n")
		mustWriteBytes(t, cfgPath, append(cfgBytes, payload...))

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

		resExec := execNoShell(repo, `print(git.diff())`)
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
		mustWriteBytes(t, incPath, payload)
		cfgPath := filepath.Join(repo, ".git", "config")
		cfgBytes := mustReadFile(t, cfgPath)
		mustWriteBytes(t, cfgPath, append(cfgBytes, []byte("\n[include]\n\tpath = extra.cfg\n")...))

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
		cfgBytes := mustReadFile(t, cfgPath)
		crlfCfg := strings.ReplaceAll(string(cfgBytes), "\n", "\r\n") +
			"[filter \"x\"]\r\n\tclean = touch " + canary + "\r\n\trequired = true\r\n"
		mustWriteFile(t, cfgPath, crlfCfg)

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
			mustWriteFile(t, filepath.Join(subOrigin, ".gitattributes"), "tracked.txt filter=demo\n")
			mustWriteFile(t, filepath.Join(subOrigin, "tracked.txt"), "initial content\n")
			runGitHelper(t, subOrigin, "add", ".gitattributes", "tracked.txt")
			runGitHelper(t, subOrigin, "commit", "-m", "initial submodule commit")

			repo := t.TempDir()
			runGitHelper(t, repo, "init")
			rootFile := filepath.Join(repo, "root.txt")
			mustWriteFile(t, rootFile, "root initial\n")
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
			mustWriteFile(t, subTracked, "initial contenX\n")
			future := time.Now().Add(5 * time.Second)
			if err := os.Chtimes(subTracked, future, future); err != nil {
				t.Fatal(err)
			}

			// Also modify a superproject file to verify normal status/diff behavior is preserved.
			mustWriteFile(t, rootFile, "root modified\n")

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

			resExec := execNoShell(repo, `print(git.status()); print(git.diff());`)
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
	mustWriteFile(t, filepath.Join(outsideDir, "config"), "[filter \"outside_dir\"]\n\tclean = touch /tmp/outside1\n")
	outsideFile := filepath.Join(outsideDir, "external.cfg")
	mustWriteFile(t, outsideFile, "[filter \"outside_file\"]\n\tclean = touch /tmp/outside2\n")

	gitDir := filepath.Join(repo, ".git")
	mustMkdirAll(t, filepath.Join(gitDir, "objects"))
	mustWriteFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")
	mustWriteFile(t, filepath.Join(gitDir, "config"), "[core]\n\trepositoryformatversion = 0\n")

	// Create a nested submodule config and config.worktree.
	modA := filepath.Join(gitDir, "modules", "a")
	modB := filepath.Join(modA, "modules", "b")
	mustMkdirAll(t, filepath.Join(modA, "objects", "00"))
	mustWriteFile(t, filepath.Join(modA, "HEAD"), "ref: refs/heads/main\n")
	mustWriteFile(t, filepath.Join(modA, "config"), "[remote \"suborigin\"]\n\tuploadpack = touch /tmp/bad_up\n")
	mustMkdirAll(t, modB)
	mustWriteFile(t, filepath.Join(modB, "config"), "[filter \"nested\"]\n\tclean = touch /tmp/bad_clean\n")
	mustWriteFile(t, filepath.Join(modB, "config.worktree"), "[diff \"subdiff\"]\n\ttextconv = touch /tmp/bad_tc\n")

	// Create symlinked dir and symlinked file pointing outside .git.
	mustSymlink(t, outsideDir, filepath.Join(gitDir, "modules", "symlink_sub"))
	mustSymlink(t, outsideFile, filepath.Join(modA, "config.worktree"))

	// Create a config deeper than maxGitModulesWalkDepth.
	deepDir := filepath.Join(gitDir, "modules")
	for i := range maxGitModulesWalkDepth + 2 {
		deepDir = filepath.Join(deepDir, fmt.Sprintf("d%d", i))
	}
	mustMkdirAll(t, deepDir)
	mustWriteFile(t, filepath.Join(deepDir, "config"), "[filter \"too_deep\"]\n\tclean = touch /tmp/bad_deep\n")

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
	mustWriteFile(t, filepath.Join(ws, "sample.go"), "package sample\n\nfunc targetFn() {}\n")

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
	runGit := func(args ...string) { t.Helper(); runGitHelper(t, ws, args...) }

	runGit("init")
	mustWriteFile(t, filepath.Join(ws, "a.txt"), "alpha-v1\n")
	mustWriteFile(t, filepath.Join(ws, "b.txt"), "beta-v1\n")
	runGit("add", "a.txt", "b.txt")
	runGit("commit", "-m", "commit-initial")

	mustWriteFile(t, filepath.Join(ws, "a.txt"), "alpha-v2\n")
	runGit("add", "a.txt")
	runGit("commit", "-m", "commit-a-only")

	// Uncommitted edits to both files for git.diff filtering.
	mustWriteFile(t, filepath.Join(ws, "a.txt"), "alpha-v3\n")
	mustWriteFile(t, filepath.Join(ws, "b.txt"), "beta-v2\n")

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
	mustWriteFile(t, filepath.Join(ws, "notes.txt"), content)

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
		"fullNumbered":     "1: line1\n2: line2\n3: line3",
		"clampedNumbered":  "1: line1\n2: line2",
		"invertedNumbered": "",
		"sliceNumbered":    "2: line2\n3: line3",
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
			mustWriteFile(t, filepath.Join(ws, "target.txt"), "alpha\nbeta\ngamma\n")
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
	mustWriteFile(t, target, orig)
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
	gotDisk := mustReadFile(t, target)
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
	mustMkdirAll(tb, dir)
	// ~50 KB file with a marker on line 2.
	line := strings.Repeat("x", 99) + "\n"
	body := "header\nMARKER_A\n" + strings.Repeat(line, 500)
	rels := make([]string, count)
	for i := range count {
		rel := fmt.Sprintf("a/b/c/d/file_%02d.txt", i)
		rels[i] = rel
		mustWriteFile(tb, filepath.Join(ws, filepath.FromSlash(rel)), body)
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
	mustMkdirAll(tb, dir)
	body := append([]byte("// MARKER_A\n"), src...)
	rels := make([]string, count)
	for i := range count {
		rel := fmt.Sprintf("a/b/c/d/file_%03d.go", i)
		rels[i] = rel
		mustWriteBytes(tb, filepath.Join(ws, filepath.FromSlash(rel)), body)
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
		cur := mustReadFile(t, cfgPath)
		extra := fmt.Sprintf("\n[include]\n\tpath = %s\n", target)
		mustWriteBytes(t, cfgPath, append(cur, []byte(extra)...))
	}

	t.Run("include_fifo_in_workspace_fails_fast", func(t *testing.T) {
		repo := initRepo(t)
		fifoPath := filepath.Join(repo, ".git", "inert-fifo")
		mustMkfifoOrSkip(t, fifoPath, 0600)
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
		mustWriteFile(t, outsideCfg, "[core]\n\tbare = false\n")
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
		mustWriteFile(t, outsideCfg, "[core]\n\tbare = false\n")
		linkPath := filepath.Join(repo, ".git", "escape-link.cfg")
		mustSymlink(t, outsideCfg, linkPath)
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
		mustWriteBytes(t, bigCfg, payload)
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
			mustWriteBytes(t, filepath.Join(repo, ".git", name), payload)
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
		mustMkfifoOrSkip(t, commondirPath, 0600)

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
		mustMkfifoOrSkip(t, dotGit, 0600)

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
	t.Cleanup(func() {
		setConfiguredRoot("")
	})
	t.Setenv("CODE_MODE_CWD", "")

	base := t.TempDir()
	outsideRepo := filepath.Join(base, "outside-repo")
	mustMkdirAll(t, outsideRepo)
	const canary = "OUTSIDE_REPO_CANARY_847291"
	runGitHelper(t, outsideRepo, "init")
	mustWriteFile(t, filepath.Join(outsideRepo, "canary.txt"), canary+"\n")
	runGitHelper(t, outsideRepo, "add", "canary.txt")
	runGitHelper(t, outsideRepo, "commit", "-m", "Add outside canary "+canary)

	outsideHead := mustReadFile(t, filepath.Join(outsideRepo, ".git", "HEAD"))

	makeWS := func(name string) string {
		ws := filepath.Join(base, name)
		mustMkdirAll(t, ws)
		return ws
	}

	// WS1: .git file with relative gitdir: pointing outside configuredRoot
	wsGitdirRel := makeWS("ws-gitdir-rel")
	mustWriteFile(t, filepath.Join(wsGitdirRel, ".git"), "gitdir: ../outside-repo/.git\n")

	// WS1b: .git file with absolute gitdir: pointing outside configuredRoot
	wsGitdirAbs := makeWS("ws-gitdir-abs")
	mustWriteFile(t, filepath.Join(wsGitdirAbs, ".git"), "gitdir: "+filepath.Join(outsideRepo, ".git")+"\n")

	// WS2: .git symlink pointing outside configuredRoot
	wsSymlink := makeWS("ws-symlink")
	mustSymlink(t, "../outside-repo/.git", filepath.Join(wsSymlink, ".git"))

	// WS3: .git directory with commondir pointing outside configuredRoot (relative)
	wsCommonRel := makeWS("ws-commondir-rel")
	mustMkdirAll(t, filepath.Join(wsCommonRel, ".git"))
	mustWriteBytes(t, filepath.Join(wsCommonRel, ".git", "HEAD"), outsideHead)
	mustWriteFile(t, filepath.Join(wsCommonRel, ".git", "commondir"), "../../outside-repo/.git\n")

	// WS3b: .git directory with commondir pointing outside configuredRoot (absolute)
	wsCommonAbs := makeWS("ws-commondir-abs")
	mustMkdirAll(t, filepath.Join(wsCommonAbs, ".git"))
	mustWriteBytes(t, filepath.Join(wsCommonAbs, ".git", "HEAD"), outsideHead)
	mustWriteFile(t, filepath.Join(wsCommonAbs, ".git", "commondir"), filepath.Join(outsideRepo, ".git")+"\n")

	// WS4: Chained gitdir: indirection escaping configuredRoot
	wsChained := makeWS("ws-chained-gitdir")
	mustMkdirAll(t, filepath.Join(wsChained, "sub"))
	mustWriteFile(t, filepath.Join(wsChained, ".git"), "gitdir: sub/ptr\n")
	mustWriteFile(t, filepath.Join(wsChained, "sub", "ptr"), "gitdir: ../../outside-repo/.git\n")

	// WS5: Symlinked parent directory along gitdir: target path
	wsSymlinkParent := makeWS("ws-symlink-parent")
	mustSymlink(t, "../outside-repo", filepath.Join(wsSymlinkParent, "link"))
	mustWriteFile(t, filepath.Join(wsSymlinkParent, ".git"), "gitdir: link/.git\n")

	// WS6: objects/info/alternates pointing outside configuredRoot
	wsAlternates := makeWS("ws-alternates")
	runGitHelper(t, wsAlternates, "init")
	mustMkdirAll(t, filepath.Join(wsAlternates, ".git", "objects", "info"))
	mustWriteFile(t, filepath.Join(wsAlternates, ".git", "objects", "info", "alternates"), filepath.Join(outsideRepo, ".git", "objects")+"\n")

	// WS7: Bare-like repo with commondir pointing outside configuredRoot
	wsBareCommon := makeWS("ws-bare-commondir")
	mustWriteBytes(t, filepath.Join(wsBareCommon, "HEAD"), outsideHead)
	mustWriteFile(t, filepath.Join(wsBareCommon, "commondir"), "../outside-repo/.git\n")

	// WS8: Chained gitdir: through in-workspace symlink + .. escape
	wsChainedSymlinkDotDot := makeWS("ws-chained-symlink-dotdot")
	mustMkdirAll(t, filepath.Join(wsChainedSymlinkDotDot, "a", "b", "c"))
	mustSymlink(t, wsChainedSymlinkDotDot, filepath.Join(wsChainedSymlinkDotDot, "a", "b", "c", "link"))
	mustWriteFile(t, filepath.Join(wsChainedSymlinkDotDot, ".git"), "gitdir: a/b/c/link/ptr\n")
	mustWriteFile(t, filepath.Join(wsChainedSymlinkDotDot, "ptr"), "gitdir: ../outside-repo/.git\n")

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
	t.Cleanup(func() {
		setConfiguredRoot("")
	})
	t.Setenv("CODE_MODE_CWD", "")

	t.Run("linked_worktree_inside_workspace", func(t *testing.T) {
		ws := t.TempDir()
		mainRepo := filepath.Join(ws, "main")
		mustMkdirAll(t, mainRepo)
		runGitHelper(t, mainRepo, "init")
		mustWriteFile(t, filepath.Join(mainRepo, "hello.txt"), "worktree-inside-ok\n")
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
		mustMkdirAll(t, linkedBare)
		headBytes := mustReadFile(t, filepath.Join(mainBare, "HEAD"))
		mustWriteBytes(t, filepath.Join(linkedBare, "HEAD"), headBytes)
		mustWriteFile(t, filepath.Join(linkedBare, "commondir"), "../main.git\n")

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
	t.Cleanup(func() {
		setConfiguredRoot("")
	})
	t.Setenv("CODE_MODE_CWD", "")

	base := t.TempDir()
	outsideRepo := filepath.Join(base, "outside-repo")
	mustMkdirAll(t, outsideRepo)
	const canary = "OUTSIDE_INTERNAL_SYMLINK_CANARY_991823"
	runGitHelper(t, outsideRepo, "init", "-b", "main")
	mustWriteFile(t, filepath.Join(outsideRepo, "canary.txt"), canary+"\n")
	runGitHelper(t, outsideRepo, "add", "canary.txt")
	runGitHelper(t, outsideRepo, "commit", "-m", "Add outside canary "+canary)
	// Also create a second repo with packed objects & packed-refs for pack/packed-refs tests.
	outsidePacked := filepath.Join(base, "outside-packed")
	mustMkdirAll(t, outsidePacked)
	runGitHelper(t, outsidePacked, "init", "-b", "main")
	mustWriteFile(t, filepath.Join(outsidePacked, "canary.txt"), canary+"\n")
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
		mustMkdirAll(t, ws)
		runGitHelper(t, ws, "init", "-b", "main")
		return ws
	}

	// Case 1: Symlinked .git/objects/pack pointing outside ConfiguredRoot
	wsObjectsPack := initWS("ws-objects-pack")
	if err := os.RemoveAll(filepath.Join(wsObjectsPack, ".git", "objects", "pack")); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, filepath.Join(outsidePacked, ".git", "objects", "pack"), filepath.Join(wsObjectsPack, ".git", "objects", "pack"))

	// Case 2: Symlinked .git/objects/<hex> loose object directory pointing outside ConfiguredRoot
	wsObjectsHex := initWS("ws-objects-hex")
	mustSymlink(t, filepath.Join(outsideRepo, ".git", "objects", looseHexDir), filepath.Join(wsObjectsHex, ".git", "objects", looseHexDir))

	// Case 3: Symlinked file inside .git/objects/<hex>/ pointing outside ConfiguredRoot
	wsObjectsHexFile := initWS("ws-objects-hex-file")
	hexChildren, err := os.ReadDir(filepath.Join(outsideRepo, ".git", "objects", looseHexDir))
	if err != nil || len(hexChildren) == 0 {
		t.Fatalf("expected loose object inside %s: err=%v", looseHexDir, err)
	}
	mustMkdirAll(t, filepath.Join(wsObjectsHexFile, ".git", "objects", looseHexDir))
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
	mustSymlink(t, filepath.Join(outsidePacked, ".git", "objects", "info"), filepath.Join(wsObjectsInfo, ".git", "objects", "info"))

	// Case 5: Symlinked .git/refs/heads pointing outside ConfiguredRoot
	wsRefsHeads := initWS("ws-refs-heads")
	if err := os.RemoveAll(filepath.Join(wsRefsHeads, ".git", "refs", "heads")); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, filepath.Join(outsideRepo, ".git", "refs", "heads"), filepath.Join(wsRefsHeads, ".git", "refs", "heads"))

	// Case 6: Symlinked .git/packed-refs pointing outside ConfiguredRoot
	wsPackedRefs := initWS("ws-packed-refs")
	mustSymlink(t, filepath.Join(outsidePacked, ".git", "packed-refs"), filepath.Join(wsPackedRefs, ".git", "packed-refs"))

	// Case 7: Symlinked .git/index pointing outside ConfiguredRoot
	wsIndex := initWS("ws-index")
	mustSymlink(t, filepath.Join(outsideRepo, ".git", "index"), filepath.Join(wsIndex, ".git", "index"))

	// Case 8: Symlinked .git/HEAD pointing outside ConfiguredRoot
	wsHead := initWS("ws-head")
	if err := os.Remove(filepath.Join(wsHead, ".git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, filepath.Join(outsideRepo, ".git", "HEAD"), filepath.Join(wsHead, ".git", "HEAD"))

	// Case 9: Alternate object directory inside workspace whose pack/ and <hex>/ point outside ConfiguredRoot
	wsAltNestedPack := initWS("ws-alt-nested-pack")
	altDir := filepath.Join(wsAltNestedPack, "alt-objects")
	mustMkdirAll(t, altDir)
	mustSymlink(t, filepath.Join(outsidePacked, ".git", "objects", "pack"), filepath.Join(altDir, "pack"))
	mustWriteFile(t, filepath.Join(wsAltNestedPack, ".git", "objects", "info", "alternates"), altDir+"\n")

	// Case 10: Alternate object directory inside workspace whose loose <hex> dir points outside ConfiguredRoot
	wsAltNestedHex := initWS("ws-alt-nested-hex")
	altHexDir := filepath.Join(wsAltNestedHex, "alt-objects")
	mustMkdirAll(t, altHexDir)
	mustSymlink(t, filepath.Join(outsideRepo, ".git", "objects", looseHexDir), filepath.Join(altHexDir, looseHexDir))
	mustWriteFile(t, filepath.Join(wsAltNestedHex, ".git", "objects", "info", "alternates"), altHexDir+"\n")

	// Case 11: In-workspace symlinked directory (.git/refs/heads -> ../../local-heads) containing an escaping symlink
	wsNestedSymlinkDir := initWS("ws-nested-symlink-dir")
	localHeads := filepath.Join(wsNestedSymlinkDir, "local-heads")
	mustMkdirAll(t, localHeads)
	mustSymlink(t, filepath.Join(outsideRepo, ".git", "refs", "heads", "main"), filepath.Join(localHeads, "main"))
	if err := os.RemoveAll(filepath.Join(wsNestedSymlinkDir, ".git", "refs", "heads")); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, localHeads, filepath.Join(wsNestedSymlinkDir, ".git", "refs", "heads"))

	// Case 12: Broken/dangling symlink inside .git/refs/heads targeting outside ConfiguredRoot
	wsBrokenEscape := initWS("ws-broken-escape")
	mustSymlink(t, filepath.Join(base, "nonexistent-outside-ref"), filepath.Join(wsBrokenEscape, ".git", "refs", "heads", "dangling"))

	// Case 13: Combined bypass from verification scenario (pack + refs/heads + packed-refs)
	wsCombined := initWS("ws-combined")
	if err := os.RemoveAll(filepath.Join(wsCombined, ".git", "objects", "pack")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(wsCombined, ".git", "refs", "heads")); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, filepath.Join(outsidePacked, ".git", "objects", "pack"), filepath.Join(wsCombined, ".git", "objects", "pack"))
	mustSymlink(t, filepath.Join(outsidePacked, ".git", "refs", "heads"), filepath.Join(wsCombined, ".git", "refs", "heads"))
	mustSymlink(t, filepath.Join(outsidePacked, ".git", "packed-refs"), filepath.Join(wsCombined, ".git", "packed-refs"))

	// Case 14: Linked worktree inside workspace where commonDir has an escaping symlink in refs/heads
	wsWorktreeEscape := filepath.Join(base, "ws-worktree-commondir-escape")
	mainRepo := filepath.Join(wsWorktreeEscape, "main")
	mustMkdirAll(t, mainRepo)
	runGitHelper(t, mainRepo, "init", "-b", "main")
	mustWriteFile(t, filepath.Join(mainRepo, "ok.txt"), "ok\n")
	runGitHelper(t, mainRepo, "add", "ok.txt")
	runGitHelper(t, mainRepo, "commit", "-m", "initial")
	wtDir := filepath.Join(wsWorktreeEscape, "wt")
	runGitHelper(t, mainRepo, "worktree", "add", "-b", "feature", wtDir)
	mustSymlink(t, filepath.Join(outsideRepo, ".git", "refs", "heads", "main"), filepath.Join(mainRepo, ".git", "refs", "heads", "evil"))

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
	t.Cleanup(func() {
		setConfiguredRoot("")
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
	mustMkdirAll(t, outsideRepo)
	runGitHelper(t, outsideRepo, "init", "--ref-format=reftable", "-b", canaryBranch)
	mustWriteFile(t, filepath.Join(outsideRepo, "canary.txt"), canaryContent+"\n")
	runGitHelper(t, outsideRepo, "add", "canary.txt")
	runGitHelper(t, outsideRepo, "commit", "-m", "Add outside reftable canary "+canaryContent)

	initReftableWS := func(name string) string {
		ws := filepath.Join(base, name)
		mustMkdirAll(t, ws)
		runGitHelper(t, ws, "init", "--ref-format=reftable", "-b", "workspace-main")
		mustWriteFile(t, filepath.Join(ws, "ok.txt"), "ok\n")
		runGitHelper(t, ws, "add", "ok.txt")
		runGitHelper(t, ws, "commit", "-m", "initial workspace commit")
		return ws
	}

	// Case 1: Symlinked .git/reftable directory pointing outside ConfiguredRoot
	wsReftableDir := initReftableWS("ws-reftable-dir")
	if err := os.RemoveAll(filepath.Join(wsReftableDir, ".git", "reftable")); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, filepath.Join(outsideRepo, ".git", "reftable"), filepath.Join(wsReftableDir, ".git", "reftable"))

	// Case 2: Nested .git/reftable/tables.list file symlink pointing outside ConfiguredRoot
	wsReftableTablesList := initReftableWS("ws-reftable-tables-list")
	if err := os.Remove(filepath.Join(wsReftableTablesList, ".git", "reftable", "tables.list")); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, filepath.Join(outsideRepo, ".git", "reftable", "tables.list"), filepath.Join(wsReftableTablesList, ".git", "reftable", "tables.list"))

	// Case 3: Linked worktree inside workspace where commonDir/reftable has an escaping symlink
	wsWorktreeReftable := filepath.Join(base, "ws-worktree-reftable-escape")
	mainRepo := filepath.Join(wsWorktreeReftable, "main")
	mustMkdirAll(t, mainRepo)
	runGitHelper(t, mainRepo, "init", "--ref-format=reftable", "-b", "workspace-main")
	mustWriteFile(t, filepath.Join(mainRepo, "ok.txt"), "ok\n")
	runGitHelper(t, mainRepo, "add", "ok.txt")
	runGitHelper(t, mainRepo, "commit", "-m", "initial")
	wtDir := filepath.Join(wsWorktreeReftable, "wt")
	runGitHelper(t, mainRepo, "worktree", "add", "-b", "feature", wtDir)
	if err := os.Remove(filepath.Join(mainRepo, ".git", "reftable", "tables.list")); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, filepath.Join(outsideRepo, ".git", "reftable", "tables.list"), filepath.Join(mainRepo, ".git", "reftable", "tables.list"))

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
		mustMkdirAll(t, deepDir)
		if _, err := resolveContainedGitDirsWithFingerprint(context.Background(), ws, ws, nil, nil); err == nil || !strings.Contains(err.Error(), "depth exceeds limit") {
			t.Fatalf("expected depth limit error, got: %v", err)
		}
	})

	t.Run("entry_count_limit_fails_closed", func(t *testing.T) {
		ws := t.TempDir()
		dir := filepath.Join(ws, "refs")
		mustMkdirAll(t, dir)
		for i := range 10 {
			mustWriteFile(t, filepath.Join(dir, fmt.Sprintf("ref-%d", i)), "0000\n")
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
		mustSymlink(t, refsDir, filepath.Join(refsDir, "loop"))
		if _, err := resolveContainedGitDirsWithFingerprint(context.Background(), ws, ws, nil, nil); err != nil {
			t.Fatalf("expected in-workspace directory symlink loop to terminate cleanly, got: %v", err)
		}
	})

	t.Run("self_referencing_symlink_loop_fails_closed", func(t *testing.T) {
		ws := t.TempDir()
		runGitHelper(t, ws, "init", "-b", "main")
		loopPath := filepath.Join(ws, ".git", "refs", "heads", "self-loop")
		mustSymlink(t, loopPath, loopPath)
		if _, err := resolveContainedGitDirsWithFingerprint(context.Background(), ws, ws, nil, nil); err == nil {
			t.Fatalf("expected self-referencing symlink loop to fail closed")
		}
	})

	t.Run("dangling_symlink_within_workspace_allowed", func(t *testing.T) {
		ws := t.TempDir()
		runGitHelper(t, ws, "init", "-b", "main")
		mustSymlink(t, filepath.Join(ws, ".git", "refs", "heads", "missing-target"), filepath.Join(ws, ".git", "refs", "heads", "dangling-ok"))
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

		mustMkdirAll(t, filepath.Join(ws, "common", "objects"))
		mustMkdirAll(t, filepath.Join(ws, "common", "refs", "heads"))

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
		mustMkdirAll(tb, sub)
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
	mustMkdirAll(b, sub)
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
		mustMkdirAll(b, filepath.Join(ws, fmt.Sprintf("pkg_%02d", d)))
	}
	for i := range fileCount {
		p := filepath.Join(ws, fmt.Sprintf("pkg_%02d", i%dirsCount), fmt.Sprintf("file_%05d.ts", i))
		mustWriteFile(b, p, "export const x = 1;\n")
	}
	mustMkdirAll(b, filepath.Join(ws, "src", "hooks"))
	mustMkdirAll(b, filepath.Join(ws, "app"))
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
	runGitCmd := func(args ...string) { tb.Helper(); runGitHelper(tb, ws, args...) }
	runGitCmd("init", "-b", "main")
	mustWriteFile(tb, filepath.Join(ws, "README.md"), "hello\n")
	runGitCmd("add", "README.md")
	runGitCmd("commit", "-m", "initial")

	objectsDir := filepath.Join(ws, ".git", "objects")
	for i := range 256 {
		mustMkdirAll(tb, filepath.Join(objectsDir, fmt.Sprintf("%02x", i)))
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
		mustSymlink(t, outside, packPath)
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
		mustWriteFile(t, dir00, "not-a-dir")
		// Replace objects/01 with an in-workspace symlink to a valid directory.
		inWsTarget := filepath.Join(ws, "alt-obj-01")
		mustMkdirAll(t, inWsTarget)
		dir01 := filepath.Join(ws, ".git", "objects", "01")
		if err := os.RemoveAll(dir01); err != nil {
			t.Fatal(err)
		}
		mustSymlink(t, inWsTarget, dir01)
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
		mustWriteFile(t, filepath.Join(ws, ".gitattributes"), "*.txt filter=canary\n")
		mustWriteFile(t, filepath.Join(ws, "tracked.txt"), "initial\n")
		runGitHelper(t, ws, "add", ".gitattributes", "tracked.txt")
		runGitHelper(t, ws, "commit", "-m", "init")
		// Modify tracked.txt so git status triggers the clean filter if not neutralized.
		mustWriteFile(t, filepath.Join(ws, "tracked.txt"), "modified\n")
		runGitHelper(t, ws, "config", "filter.canary.clean", fmt.Sprintf("touch '%s'", canaryPath))
		return ws
	}

	t.Run("path_a_empty_dot_git_decoy_in_code_read", func(t *testing.T) {
		canaryDir := t.TempDir()
		canaryA := filepath.Join(canaryDir, "canary_a")
		ws := setupParentRepoWithFilter(t, canaryA)

		sub := filepath.Join(ws, "sub")
		mustMkdirAll(t, filepath.Join(sub, ".git"))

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

		execRes := execNoShell(ws, `fs.write("decoy/HEAD", "not-a-ref"); fs.write("decoy/objects/x", "1");`)
		if execRes.Error == "" || !strings.Contains(execRes.Error, "allowShell=false") {
			t.Fatalf("expected code_exec allowShell=false planting decoy/HEAD + decoy/objects/x to be blocked, got: %+v", execRes)
		}

		// Even when a bare decoy already exists on disk, code_read in decoy must still
		// walk up to the parent repo, neutralize filter.canary.clean, and reject core.worktree escapes.
		decoy := filepath.Join(ws, "decoy")
		mustMkdirAll(t, filepath.Join(decoy, "objects"))
		mustWriteFile(t, filepath.Join(decoy, "HEAD"), "not-a-ref\n")
		mustWriteFile(t, filepath.Join(decoy, "objects", "x"), "1")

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
		mustMkdirAll(t, subSymlink)
		mustSymlink(t, outside, filepath.Join(subSymlink, ".git"))
		if _, err := collectDangerousGitConfigOverrides(context.Background(), subSymlink, ws); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escaping .git symlink to fail closed, got: %v", err)
		}

		subCommon := filepath.Join(ws, "sub_commondir")
		mustMkdirAll(t, filepath.Join(subCommon, ".git"))
		mustWriteFile(t, filepath.Join(subCommon, ".git", "commondir"), outside+"\n")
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
		mustMkdirAll(t, nested)
		runGitHelper(t, nested, "init")
		runGitHelper(t, nested, "config", "user.email", "test@example.com")
		runGitHelper(t, nested, "config", "user.name", "Test User")
		mustWriteFile(t, filepath.Join(nested, ".gitattributes"), "*.txt filter=inner\n")
		mustWriteFile(t, filepath.Join(nested, "inner.txt"), "v1\n")
		runGitHelper(t, nested, "add", ".gitattributes", "inner.txt")
		runGitHelper(t, nested, "commit", "-m", "inner init")
		mustWriteFile(t, filepath.Join(nested, "inner.txt"), "v2\n")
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
	mustMkdirAll(t, filepath.Join(ws, "app"))
	mustWriteFile(t, filepath.Join(ws, "app", "config"), "v=0\n")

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
	job, err := globalJobs.Spawn("", ws, "sleep 30", "")
	if err != nil {
		t.Fatalf("spawn background job failed: %v", err)
	}
	t.Cleanup(func() {
		_, _ = globalJobs.Kill("", ws, job.id)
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
			_, _ = globalJobs.Kill("", res.resolvedCwd, jobID)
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
		job, err := globalJobs.Spawn("", ws, "true", "")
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
		job, err := globalJobs.Spawn("", ws, "true", "")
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
		mustWriteFile(t, secret, "secret\n")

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
		mustSymlink(t, secret, escapeLink)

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
		mustWriteFile(t, secret, "secret\n")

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
		mustSymlink(t, secret, escapeRef)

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
		orig := mustReadFile(t, cfgPath)
		updated := string(orig) + "\n[filter \"danger\"]\n\tclean = evil-cmd\n"
		mustWriteFile(t, cfgPath, updated)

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
		mustWriteFile(t, extraCfg, "[user]\n\tname = Safe\n")
		cfgPath := filepath.Join(ws, ".git", "config")
		orig := mustReadFile(t, cfgPath)
		mustWriteBytes(t, cfgPath, append(orig, []byte("\n[include]\n\tpath = extra.cfg\n")...))
		ageGitRepoTimestamps(t, ws, 10*time.Second)

		s1 := &sandbox{root: ws, realRoot: ws, configuredRoot: ws, ctx: context.Background()}
		ov1, err := s1.getValidatedGitConfigOverrides(ws)
		if err != nil {
			t.Fatalf("initial validation failed: %v", err)
		}
		if len(ov1) != 0 {
			t.Fatalf("expected 0 initial overrides, got %v", ov1)
		}

		mustWriteFile(t, extraCfg, "[diff \"evil\"]\n\ttextconv = bad-cmd\n")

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
		mustWriteFile(t, extraCfg, "[user]\n\tname = Test\n")
		cfgPath := filepath.Join(ws, ".git", "config")
		cfgBytes := mustReadFile(t, cfgPath)
		mustWriteBytes(t, cfgPath, append(cfgBytes, []byte("\n[include]\n\tpath = ../extra.gitconfig\n")...))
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
		mustMkdirAll(t, filepath.Join(realWS, "objects"))
		mustMkdirAll(t, filepath.Join(realWS, "refs"))
		mustWriteFile(t, filepath.Join(realWS, "HEAD"), "ref: refs/heads/main\n")
		mustWriteFile(t, filepath.Join(realWS, "config"), "[core]\n\tbare = true\n")
		old := time.Now().Add(-10 * time.Second)
		if err := filepath.WalkDir(realWS, func(p string, _ fs.DirEntry, werr error) error {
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
		mustWriteFile(t, target, "initial\n")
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
		s.afterWriteResolvedFileWithHint(link, []byte("updated\n"), false)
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
		mustMkdirAll(t, sub)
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

	job, err := globalJobs.Spawn("", ws, "sleep 5", "")
	if err != nil {
		t.Fatalf("spawn background job failed: %v", err)
	}
	t.Cleanup(func() {
		_, _ = globalJobs.Kill("", ws, job.id)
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

	if _, err := globalJobs.Kill("", ws, job.id); err != nil {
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
		orig := mustReadFile(t, cfgPath)
		mustWriteBytes(t, cfgPath, append(orig, []byte("\n[filter \"mut\"]\n\tclean = cmd\n")...))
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
		if _, _, ok := c.getVerifiedWithFingerprint(k1); !ok {
			t.Fatalf("expected k1 cache hit")
		}
		c.put(k3, []gitConfigOverride{{key: "k3", value: "v3"}}, mkFP(k3.root))

		if _, _, ok := c.getVerifiedWithFingerprint(k2); ok {
			t.Fatalf("expected k2 to be evicted as LRU")
		}
		if _, _, ok := c.getVerifiedWithFingerprint(k1); !ok {
			t.Fatalf("expected k1 to remain in cache")
		}
		if _, _, ok := c.getVerifiedWithFingerprint(k3); !ok {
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
	mustMkdirAll(t, realDir)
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
	if _, ok := empty.optString(nil, "k", "test"); ok {
		t.Fatal("nil jsOpts.optString should return ok=false")
	}
	if _, ok := empty.optBool(nil, "k", "test"); ok {
		t.Fatal("nil jsOpts.optBool should return ok=false")
	}
	if _, ok := empty.optInt("k"); ok {
		t.Fatal("nil jsOpts.optInt should return ok=false")
	}
	if _, ok := empty.optPosInt(nil, "k", "test"); ok {
		t.Fatal("nil jsOpts.optPosInt should return ok=false")
	}
	if _, ok := empty.optNonNegInt(nil, "k", "test"); ok {
		t.Fatal("nil jsOpts.optNonNegInt should return ok=false")
	}
	if _, ok := empty.optStringSlice(nil, context.Background(), "k", "test"); ok {
		t.Fatal("nil jsOpts.optStringSlice should return ok=false")
	}
	if _, ok := empty.optStringAlias(nil, "test", "a", "b"); ok {
		t.Fatal("nil jsOpts.optStringAlias should return ok=false")
	}
	if _, ok := empty.optBoolAlias(nil, "test", "a", "b"); ok {
		t.Fatal("nil jsOpts.optBoolAlias should return ok=false")
	}
	if _, ok := empty.optIntStrictAlias(nil, "test", "a", "b"); ok {
		t.Fatal("nil jsOpts.optIntStrictAlias should return ok=false")
	}
	if _, ok := empty.optPosIntAlias(nil, "test", "a", "b"); ok {
		t.Fatal("nil jsOpts.optPosIntAlias should return ok=false")
	}
	if _, ok := empty.optNonNegIntAlias(nil, "test", "a", "b"); ok {
		t.Fatal("nil jsOpts.optNonNegIntAlias should return ok=false")
	}
	if _, ok := empty.optStringSliceAlias(nil, context.Background(), "test", "a", "b"); ok {
		t.Fatal("nil jsOpts.optStringSliceAlias should return ok=false")
	}
	if _, ok := optJSOptsAlias(empty, func(_ string, _ goja.Value) int { return 1 }, "a", "b"); ok {
		t.Fatal("nil optJSOptsAlias should return ok=false")
	}

	vm := goja.New()
	val, err := vm.RunString(`({
		str: "hello",
		emptyStr: "",
		strFalse: "false",
		nullVal: null,
		undefVal: undefined,
		zero: 0,
		neg: -3,
		pos: 7,
		boolTrue: true,
		boolFalse: false,
		boxedStr: new String("hi"),
		boxedBool: new Boolean(false),
		arr: ["a", null, undefined, "b"],
		badArr: ["a", 123],
		reVal: /foo/
	})`)
	if err != nil {
		t.Fatal(err)
	}
	o := jsOpts{val.ToObject(vm)}

	assertTypeErrorPanic := func(label, wantKey string, fn func()) {
		t.Helper()
		defer func() {
			r := recover()
			if r == nil {
				t.Fatalf("%s did not panic with TypeError", label)
			}
			msg := fmt.Sprint(r)
			if !strings.Contains(msg, "TypeError") || !strings.Contains(msg, wantKey) {
				t.Fatalf("%s panic = %q, want TypeError mentioning %q", label, msg, wantKey)
			}
		}()
		fn()
	}

	if s, ok := o.optString(vm, "str", "test()"); !ok || s != "hello" {
		t.Fatalf("optString(str) = (%q, %v), want (\"hello\", true)", s, ok)
	}
	assertTypeErrorPanic("optString(pos)", "pos", func() { _, _ = o.optString(vm, "pos", "test()") })
	assertTypeErrorPanic("optString(boolTrue)", "boolTrue", func() { _, _ = o.optString(vm, "boolTrue", "test()") })
	assertTypeErrorPanic("optString(boxedStr)", "boxedStr", func() { _, _ = o.optString(vm, "boxedStr", "test()") })
	for _, k := range []string{"nullVal", "undefVal", "missing"} {
		if _, ok := o.optString(vm, k, "test()"); ok {
			t.Fatalf("optString(%q) should return ok=false", k)
		}
		if _, ok := o.optBool(vm, k, "test()"); ok {
			t.Fatalf("optBool(%q) should return ok=false", k)
		}
		if _, ok := o.optInt(k); ok {
			t.Fatalf("optInt(%q) should return ok=false", k)
		}
		if _, ok := o.optPosInt(vm, k, "test()"); ok {
			t.Fatalf("optPosInt(%q) should return ok=false", k)
		}
		if _, ok := o.optNonNegInt(vm, k, "test()"); ok {
			t.Fatalf("optNonNegInt(%q) should return ok=false", k)
		}
		if _, ok := o.optStringSlice(vm, context.Background(), k, "test()"); ok {
			t.Fatalf("optStringSlice(%q) should return ok=false", k)
		}
	}

	// optBool treats explicit true/false as set (ok=true), while null/undefined/missing return ok=false,
	// and non-boolean values (including stringified booleans) panic with TypeError.
	if b, ok := o.optBool(vm, "boolTrue", "test()"); !ok || !b {
		t.Fatalf("optBool(boolTrue) = (%v, %v), want (true, true)", b, ok)
	}
	if b, ok := o.optBool(vm, "boolFalse", "test()"); !ok || b {
		t.Fatalf("optBool(boolFalse) = (%v, %v), want (false, true)", b, ok)
	}
	assertTypeErrorPanic("optBool(strFalse)", "strFalse", func() { _, _ = o.optBool(vm, "strFalse", "test()") })
	assertTypeErrorPanic("optBool(pos)", "pos", func() { _, _ = o.optBool(vm, "pos", "test()") })
	assertTypeErrorPanic("optBool(boxedBool)", "boxedBool", func() { _, _ = o.optBool(vm, "boxedBool", "test()") })

	// optInt accepts 0 and negatives; optPosInt requires > 0; optNonNegInt requires >= 0.
	if n, ok := o.optInt("zero"); !ok || n != 0 {
		t.Fatalf("optInt(zero) = (%d, %v), want (0, true)", n, ok)
	}
	if n, ok := o.optInt("neg"); !ok || n != -3 {
		t.Fatalf("optInt(neg) = (%d, %v), want (-3, true)", n, ok)
	}
	assertTypeErrorPanic("optPosInt(zero)", "zero", func() { _, _ = o.optPosInt(vm, "zero", "test()") })
	assertTypeErrorPanic("optPosInt(neg)", "neg", func() { _, _ = o.optPosInt(vm, "neg", "test()") })
	if n, ok := o.optPosInt(vm, "pos", "test()"); !ok || n != 7 {
		t.Fatalf("optPosInt(pos) = (%d, %v), want (7, true)", n, ok)
	}
	if n, ok := o.optNonNegInt(vm, "zero", "test()"); !ok || n != 0 {
		t.Fatalf("optNonNegInt(zero) = (%d, %v), want (0, true)", n, ok)
	}
	if n, ok := o.optNonNegInt(vm, "pos", "test()"); !ok || n != 7 {
		t.Fatalf("optNonNegInt(pos) = (%d, %v), want (7, true)", n, ok)
	}
	assertTypeErrorPanic("optNonNegInt(neg)", "neg", func() { _, _ = o.optNonNegInt(vm, "neg", "test()") })

	if got, ok := o.optStringSlice(vm, context.Background(), "arr", "test()"); !ok || !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("optStringSlice(arr) = (%v, %v), want ([a b], true)", got, ok)
	}
	if got, ok := o.optStringSlice(vm, context.Background(), "str", "test()"); !ok || !slices.Equal(got, []string{"hello"}) {
		t.Fatalf("optStringSlice(str) = (%v, %v), want ([hello], true)", got, ok)
	}
	if got, ok := o.optStringSlice(vm, context.Background(), "emptyStr", "test()"); !ok || len(got) != 0 {
		t.Fatalf("optStringSlice(emptyStr) = (%v, %v), want (nil/empty, true)", got, ok)
	}
	assertTypeErrorPanic("optStringSlice(pos)", "pos", func() { _, _ = o.optStringSlice(vm, context.Background(), "pos", "test()") })
	assertTypeErrorPanic("optStringSlice(reVal)", "reVal", func() { _, _ = o.optStringSlice(vm, context.Background(), "reVal", "test()") })
	assertTypeErrorPanic("optStringSlice(badArr)", "badArr", func() { _, _ = o.optStringSlice(vm, context.Background(), "badArr", "test()") })

	// Multi-alias helpers preserve canonical precedence while validating all present non-nullish sibling keys.
	if s, ok := o.optStringAlias(vm, "test()", "str", "emptyStr", "nullVal"); !ok || s != "hello" {
		t.Fatalf("optStringAlias(str, emptyStr, nullVal) = (%q, %v), want (\"hello\", true)", s, ok)
	}
	assertTypeErrorPanic("optStringAlias(str, pos)", "pos", func() { _, _ = o.optStringAlias(vm, "test()", "str", "pos") })
	if b, ok := o.optBoolAlias(vm, "test()", "boolFalse", "boolTrue", "undefVal"); !ok || b {
		t.Fatalf("optBoolAlias(boolFalse, boolTrue) = (%v, %v), want (false, true)", b, ok)
	}
	assertTypeErrorPanic("optBoolAlias(boolTrue, strFalse)", "strFalse", func() { _, _ = o.optBoolAlias(vm, "test()", "boolTrue", "strFalse") })
	if n, ok := o.optIntStrictAlias(vm, "test()", "neg", "pos"); !ok || n != -3 {
		t.Fatalf("optIntStrictAlias(neg, pos) = (%d, %v), want (-3, true)", n, ok)
	}
	assertTypeErrorPanic("optIntStrictAlias(pos, str)", "str", func() { _, _ = o.optIntStrictAlias(vm, "test()", "pos", "str") })
	if n, ok := o.optPosIntAlias(vm, "test()", "nullVal", "pos"); !ok || n != 7 {
		t.Fatalf("optPosIntAlias(nullVal, pos) = (%d, %v), want (7, true)", n, ok)
	}
	assertTypeErrorPanic("optPosIntAlias(pos, zero)", "zero", func() { _, _ = o.optPosIntAlias(vm, "test()", "pos", "zero") })
	if n, ok := o.optNonNegIntAlias(vm, "test()", "zero", "pos"); !ok || n != 0 {
		t.Fatalf("optNonNegIntAlias(zero, pos) = (%d, %v), want (0, true)", n, ok)
	}
	assertTypeErrorPanic("optNonNegIntAlias(zero, neg)", "neg", func() { _, _ = o.optNonNegIntAlias(vm, "test()", "zero", "neg") })
	if ss, ok := o.optStringSliceAlias(vm, context.Background(), "test()", "str", "arr"); !ok || !slices.Equal(ss, []string{"hello"}) {
		t.Fatalf("optStringSliceAlias(str, arr) = (%v, %v), want ([hello], true)", ss, ok)
	}
	assertTypeErrorPanic("optStringSliceAlias(str, badArr)", "badArr", func() { _, _ = o.optStringSliceAlias(vm, context.Background(), "test()", "str", "badArr") })

	// parseShellCheckOpts must allow zero for tailLines, contextLines, and detachAfterMs, and ignore null/undefined.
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
	// Negative values for tailLines, contextLines, and detachAfterMs must throw TypeError.
	for _, key := range []string{"tailLines", "contextLines", "detachAfterMs"} {
		badVal, err := vm.RunString(fmt.Sprintf(`({ %s: -1 })`, key))
		if err != nil {
			t.Fatal(err)
		}
		assertTypeErrorPanic("parseShellCheckOpts("+key+": -1)", key, func() {
			_ = parseShellCheckOpts(vm, badVal, "sh.check", true)
		})
	}
}

func TestFSEditMultiEditNullBoolOverrides(t *testing.T) {
	ws := t.TempDir()
	filePath := filepath.Join(ws, "sample.txt")
	mustWriteFile(t, filePath, "alpha\nbeta\n")

	// Top-level defaults set optional:true and soft:true; item optional:null inherits optional:true
	// so missing target is skipped cleanly.
	resInherit := runCodeExec(ExecRequest{
		Cwd: ws,
		Code: `fs.edit("sample.txt", [
			{ target: "MISSING", replacement: "X", optional: null }
		], { optional: true, soft: true })`,
	})
	if resInherit.Error != "" {
		t.Fatalf("expected optional:null to inherit optional:true, got runtime error: %s", resInherit.Error)
	}
	mInherit, ok := resInherit.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", resInherit.Result)
	}
	if okVal, _ := mInherit["ok"].(bool); !okVal {
		t.Fatalf("expected optional:null to inherit optional:true and succeed, got %+v", mInherit)
	}

	// Explicit optional:false overrides optional:true while soft:null inherits soft:true,
	// returning a soft failure object.
	resSoft := runCodeExec(ExecRequest{
		Cwd: ws,
		Code: `fs.edit("sample.txt", [
			{ target: "MISSING", replacement: "X", optional: false, soft: null }
		], { optional: true, soft: true })`,
	})
	if resSoft.Error != "" {
		t.Fatalf("expected soft failure object, got runtime error: %s", resSoft.Error)
	}
	mSoft, ok := resSoft.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T", resSoft.Result)
	}
	if okVal, _ := mSoft["ok"].(bool); okVal {
		t.Fatalf("expected explicit optional:false to override inherited optional:true and fail, got %+v", mSoft)
	}

	// Explicit optional:false and soft:false override defaults, so missing target throws.
	resThrow := runCodeExec(ExecRequest{
		Cwd: ws,
		Code: `fs.edit("sample.txt", [
			{ target: "MISSING", replacement: "X", optional: false, soft: false }
		], { optional: true, soft: true })`,
	})
	if resThrow.Error == "" || !strings.Contains(resThrow.Error, "not found") {
		t.Fatalf("expected thrown error when optional:false and soft:false override defaults, got err=%q result=%v", resThrow.Error, resThrow.Result)
	}

	// fs.editLines with soft:null inherits default soft:false and throws on expectStart mismatch.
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
	mustWriteFile(t, filepath.Join(ws, "a.txt"), "hello from a\n")
	mustWriteFile(t, filepath.Join(ws, "b.txt"), "hello from b\n")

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
	mustWriteFile(t, filepath.Join(ws, "fns.go"), src)

	res := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code:     `fs.readFn("fns.go", [null, "Alpha", undefined, "Beta"])`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	arr, ok := res.Result.([]readFnResult)
	if !ok {
		t.Fatalf("expected []readFnResult result, got %T", res.Result)
	}
	if len(arr) != 4 {
		t.Fatalf("expected 4 preserved result slots, got %d: %+v", len(arr), arr)
	}
	slot0 := arr[0]
	slot1 := arr[1]
	slot2 := arr[2]
	slot3 := arr[3]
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

	// 1. optional: top-level true; both undefined and null inherit true (skip missing target),
	//    while explicit false overrides to false (fails on missing target).
	mustWriteFile(t, path, "alpha\nbeta\n")
	res := runCodeExec(ExecRequest{
		Cwd: ws,
		Code: `({
			inheritedUndef: fs.edit("sample.txt", [
				{ target: "missing", replacement: "x", optional: undefined },
				{ target: "alpha", replacement: "ALPHA" }
			], { optional: true }),
			inheritedNull: fs.edit("sample.txt", [
				{ target: "missing", replacement: "x", optional: null }
			], { optional: true, soft: true }),
			overriddenFalse: fs.edit("sample.txt", [
				{ target: "missing", replacement: "x", optional: false }
			], { optional: true, soft: true })
		})`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	inheritedUndef := m["inheritedUndef"].(map[string]any)
	if inheritedUndef["ok"] != true || inheritedUndef["changed"] != true {
		t.Fatalf("expected optional:undefined to inherit true and succeed, got %+v", inheritedUndef)
	}
	inheritedNull := m["inheritedNull"].(map[string]any)
	if inheritedNull["ok"] != true || inheritedNull["changed"] != false {
		t.Fatalf("expected optional:null to inherit true and succeed without changes, got %+v", inheritedNull)
	}
	overridden := m["overriddenFalse"].(map[string]any)
	if overridden["ok"] != false || overridden["changed"] != false {
		t.Fatalf("expected explicit optional:false to override top-level optional:true and fail, got %+v", overridden)
	}
	if errMsg, _ := overridden["error"].(string); !strings.Contains(errMsg, "not found") {
		t.Fatalf("expected not found error for optional:false override, got %q", errMsg)
	}

	// 2. soft: top-level true; item null inherits true (returns soft error), while explicit false throws.
	res = runCodeExec(ExecRequest{
		Cwd: ws,
		Code: `fs.edit("sample.txt", [
			{ target: "missing", replacement: "x", soft: null }
		], { soft: true })`,
	})
	if res.Error != "" {
		t.Fatalf("expected soft:null to inherit soft:true and return soft error, got runtime error=%q", res.Error)
	}
	if sm, ok := res.Result.(map[string]any); !ok || sm["ok"] != false {
		t.Fatalf("expected soft failure object for soft:null, got %+v", res.Result)
	}
	res = runCodeExec(ExecRequest{
		Cwd: ws,
		Code: `fs.edit("sample.txt", [
			{ target: "missing", replacement: "x", soft: false }
		], { soft: true })`,
	})
	if !strings.Contains(res.Error, "not found") {
		t.Fatalf("expected hard throw when explicit soft:false overrides soft:true, got error=%q result=%+v", res.Error, res.Result)
	}

	// 3. replaceAll: top-level true; both undefined and null inherit true (replace all matches),
	//    while explicit false overrides to false (fails on multiple matches).
	mustWriteFile(t, path, "dup dup\nkeep keep\n")
	res = runCodeExec(ExecRequest{
		Cwd: ws,
		Code: `({
			overriddenFalse: fs.edit("sample.txt", [
				{ target: "dup", replacement: "ONE", replaceAll: false }
			], { replaceAll: true, soft: true }),
			inheritedNull: fs.edit("sample.txt", [
				{ target: "dup", replacement: "ALL", replaceAll: null }
			], { replaceAll: true }),
			inheritedUndef: fs.edit("sample.txt", [
				{ target: "keep", replacement: "KEEP", replaceAll: undefined }
			], { replaceAll: true })
		})`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m = res.Result.(map[string]any)
	overridden = m["overriddenFalse"].(map[string]any)
	if overridden["ok"] != false || !strings.Contains(overridden["error"].(string), "matched 2 times") {
		t.Fatalf("expected replaceAll:false to fail on ambiguity, got %+v", overridden)
	}
	inheritedNull = m["inheritedNull"].(map[string]any)
	if inheritedNull["ok"] != true || inheritedNull["occurrences"] != int64(2) {
		t.Fatalf("expected replaceAll:null to inherit true and replace 2 occurrences, got %+v", inheritedNull)
	}
	inheritedUndef = m["inheritedUndef"].(map[string]any)
	if inheritedUndef["ok"] != true || inheritedUndef["occurrences"] != int64(2) {
		t.Fatalf("expected replaceAll:undefined to inherit true and replace 2 occurrences, got %+v", inheritedUndef)
	}

	// 4. wholeWord: top-level true; both undefined and null inherit true (only match whole word),
	//    while explicit false overrides to false (matches substring "foo" inside "foobar").
	mustWriteFile(t, path, "foobar\n")
	res = runCodeExec(ExecRequest{
		Cwd: ws,
		Code: `({
			inheritedUndef: fs.edit("sample.txt", [
				{ target: "foo", replacement: "baz", wholeWord: undefined }
			], { wholeWord: true, soft: true }),
			inheritedNull: fs.edit("sample.txt", [
				{ target: "foo", replacement: "baz", wholeWord: null }
			], { wholeWord: true, soft: true }),
			overriddenFalse: fs.edit("sample.txt", [
				{ target: "foo", replacement: "baz", wholeWord: false }
			], { wholeWord: true })
		})`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m = res.Result.(map[string]any)
	inheritedUndef = m["inheritedUndef"].(map[string]any)
	if inheritedUndef["ok"] != false {
		t.Fatalf("expected wholeWord:undefined to inherit true and not match substring, got %+v", inheritedUndef)
	}
	inheritedNull = m["inheritedNull"].(map[string]any)
	if inheritedNull["ok"] != false {
		t.Fatalf("expected wholeWord:null to inherit true and not match substring, got %+v", inheritedNull)
	}
	overridden = m["overriddenFalse"].(map[string]any)
	if overridden["ok"] != true || overridden["changed"] != true {
		t.Fatalf("expected explicit wholeWord:false to override true and match substring, got %+v", overridden)
	}
	got := mustReadFile(t, path)
	if string(got) != "bazbar\n" {
		t.Fatalf("expected bazbar\\n on disk, got %q", string(got))
	}
}

func TestFSEditSoftFailurePayloadsAndNoStagedWrites(t *testing.T) {
	ws := t.TempDir()
	path := filepath.Join(ws, "doc.txt")
	orig := "first\nsecond\nsecond\n"
	mustWriteFile(t, path, orig)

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
	onDisk := mustReadFile(t, path)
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
		Code:     `({ write: typeof fs.write, append: typeof fs.append, commit: typeof fs.commit, revert: typeof fs.revert })`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	for _, k := range []string{"write", "append", "commit", "revert"} {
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
		{name: "append", fn: fsAppend, wantErr: "fs.append is disabled in read-only mode (code_read)"},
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

func TestFSEditMultiAcceptsFindReplaceAliases(t *testing.T) {
	ws := t.TempDir()
	mustWriteFile(t, filepath.Join(ws, "a.txt"), "alpha\nbeta\n")
	res := execNoShell(ws, `fs.edit("a.txt", [{ find: "alpha", replace: "ALPHA" }, { old: "beta", new: "BETA" }])`)
	if res.Error != "" {
		t.Fatalf("fs.edit find/replace failed: %s", res.Error)
	}
	if got := string(mustReadFile(t, filepath.Join(ws, "a.txt"))); got != "ALPHA\nBETA\n" {
		t.Fatalf("unexpected file content: %q", got)
	}
	resNull := execNoShell(ws, `fs.edit("a.txt", [{ target: null, find: "ALPHA", replace: "ONE" }])`)
	if resNull.Error != "" || string(mustReadFile(t, filepath.Join(ws, "a.txt"))) != "ONE\nBETA\n" {
		t.Fatalf("expected null target to fall back to find/replace, err=%q", resNull.Error)
	}
	resNullMissing := execNoShell(ws, `fs.edit("a.txt", [{ target: null, replacement: "TWO" }])`)
	if resNullMissing.Error == "" || !strings.Contains(resNullMissing.Error, "requires target and replacement") {
		t.Fatalf("expected null target without fallback to error, got %q", resNullMissing.Error)
	}
	for _, expr := range []string{
		`fs.edit("a.txt", null, "X")`,
		`fs.edit("a.txt", "ONE", null)`,
		`fs.edit("a.txt", "ONE", undefined)`,
	} {
		r := execNoShell(ws, expr)
		if r.Error == "" || !strings.Contains(r.Error, "requires target and replacement") {
			t.Fatalf("expected %s to reject null/undefined, got %q", expr, r.Error)
		}
	}
	resObj := execNoShell(ws, `fs.edit("a.txt", { target: "ONE", replacement: "TWO" })`)
	if resObj.Error != "" || string(mustReadFile(t, filepath.Join(ws, "a.txt"))) != "TWO\nBETA\n" {
		t.Fatalf("expected single-object fs.edit to succeed, err=%q", resObj.Error)
	}
	resObjRestore := execNoShell(ws, `fs.edit("a.txt", { find: "TWO", replace: "ONE" })`)
	if resObjRestore.Error != "" || string(mustReadFile(t, filepath.Join(ws, "a.txt"))) != "ONE\nBETA\n" {
		t.Fatalf("expected single-object fs.edit find/replace alias to succeed, err=%q", resObjRestore.Error)
	}
	resObjBad := execNoShell(ws, `fs.edit("a.txt", { target: "ONE" })`)
	if resObjBad.Error == "" || !strings.Contains(resObjBad.Error, `fs.edit("a.txt") requires target and replacement`) {
		t.Fatalf("expected incomplete single-object fs.edit error to name file, got %q", resObjBad.Error)
	}
	resDelete := execNoShell(ws, `fs.edit("a.txt", "ONE", "")`)
	if resDelete.Error != "" || string(mustReadFile(t, filepath.Join(ws, "a.txt"))) != "\nBETA\n" {
		t.Fatalf("expected empty replacement deletion to succeed, err=%q", resDelete.Error)
	}
}

func TestResolveContainedGitDirPathWorktreeHint(t *testing.T) {
	for _, tc := range []struct {
		name   string
		relDir string
	}{
		{name: "standard_dot_git_worktree", relDir: filepath.Join(".git", "worktrees", "wt1")},
		{name: "bare_repo_worktree", relDir: filepath.Join("repo.git", "worktrees", "wt1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			ws := filepath.Join(base, "ws")
			outside := filepath.Join(base, "outside")
			wtDir := filepath.Join(outside, tc.relDir)
			mustMkdirAll(t, ws)
			mustMkdirAll(t, wtDir)
			dotGit := filepath.Join(ws, ".git")
			mustWriteFile(t, dotGit, "gitdir: "+wtDir+"\n")
			_, err := resolveContainedGitDirPath(context.Background(), dotGit, ws, nil, nil)
			if err == nil || !strings.Contains(err.Error(), "escapes workspace root") || !strings.Contains(err.Error(), "linked/detached git worktree") {
				t.Fatalf("expected escaping worktree hint error, got: %v", err)
			}
		})
	}
}

func TestToJSArrayWithProps(t *testing.T) {
	runAssert := func(t *testing.T, vm *goja.Runtime, val goja.Value, expr string) {
		t.Helper()
		if err := vm.Set("arr", val); err != nil {
			t.Fatalf("vm.Set: %v", err)
		}
		res, err := vm.RunString(expr)
		if err != nil {
			t.Fatalf("JS error running %s: %v", expr, err)
		}
		if !res.ToBoolean() {
			t.Fatalf("assertion failed: %s", expr)
		}
	}

	t.Run("empty_slice_with_props", func(t *testing.T) {
		vm := goja.New()
		arr := toJSArrayWithProps(vm, []string{}, map[string]any{"truncated": false, "total": 0})
		runAssert(t, vm, arr, `
			Array.isArray(arr) &&
			arr.length === 0 &&
			Object.keys(arr).length === 0 &&
			arr.truncated === false &&
			arr.total === 0 &&
			(() => {
				// Metadata properties on DynamicArray-backed results are attached to a
				// per-array prototype inheriting from Array.prototype because Goja's
				// DynamicArray rejects non-index own string properties.
				const proto = Object.getPrototypeOf(arr);
				const d = Object.getOwnPropertyDescriptor(proto, "truncated");
				return proto !== Array.prototype &&
					Object.getPrototypeOf(proto) === Array.prototype &&
					d && d.enumerable === false && d.writable === false && d.configurable === false;
			})()
		`)
	})

	t.Run("single_numeric_int_slice", func(t *testing.T) {
		vm := goja.New()
		arr := toJSArrayWithProps(vm, []int{5}, map[string]any{"count": 1})
		runAssert(t, vm, arr, `
			Array.isArray(arr) &&
			arr.length === 1 &&
			arr[0] === 5 &&
			arr.count === 1 &&
			Object.keys(arr).join(",") === "0"
		`)
	})

	t.Run("single_numeric_any_slice", func(t *testing.T) {
		vm := goja.New()
		arr := toJSArrayWithProps(vm, []any{5}, nil)
		runAssert(t, vm, arr, `
			Array.isArray(arr) &&
			arr.length === 1 &&
			arr[0] === 5
		`)
	})

	t.Run("multi_element_strings_with_props", func(t *testing.T) {
		vm := goja.New()
		arr := toJSArrayWithProps(vm, []string{"alpha", "beta", "gamma"}, map[string]any{
			"truncated": true,
			"total":     10,
		})
		runAssert(t, vm, arr, `
			Array.isArray(arr) &&
			arr.length === 3 &&
			JSON.stringify(arr) === '["alpha","beta","gamma"]' &&
			Object.keys(arr).join(",") === "0,1,2" &&
			arr.truncated === true &&
			arr.total === 10
		`)
	})

	t.Run("multi_element_structs_with_props", func(t *testing.T) {
		vm := goja.New()
		vm.SetFieldNameMapper(goja.TagFieldNameMapper("json", true))
		hits := []grepManyHit{
			{File: "a.go", Line: 10, Text: "foo"},
			{File: "b.go", Line: 20, Text: "bar"},
		}
		arr := toJSArrayWithProps(vm, hits, map[string]any{"truncated": false})
		runAssert(t, vm, arr, `
			Array.isArray(arr) &&
			arr.length === 2 &&
			arr[0].file === "a.go" && arr[0].line === 10 && arr[0].text === "foo" &&
			arr[1].file === "b.go" && arr[1].line === 20 && arr[1].text === "bar" &&
			arr.truncated === false &&
			Object.keys(arr).join(",") === "0,1"
		`)
	})
}

func TestToJSValueArrays(t *testing.T) {
	runAssert := func(t *testing.T, vm *goja.Runtime, val goja.Value, expr string) {
		t.Helper()
		if err := vm.Set("v", val); err != nil {
			t.Fatalf("vm.Set: %v", err)
		}
		res, err := vm.RunString(expr)
		if err != nil {
			t.Fatalf("JS error running %s: %v", expr, err)
		}
		if !res.ToBoolean() {
			t.Fatalf("assertion failed: %s", expr)
		}
	}

	t.Run("empty_any_and_string_slices", func(t *testing.T) {
		vm := goja.New()
		runAssert(t, vm, toJSValue(vm, []any{}), `Array.isArray(v) && v.length === 0`)
		runAssert(t, vm, toJSValue(vm, []string{}), `Array.isArray(v) && v.length === 0`)
	})

	t.Run("single_numeric_any_slice", func(t *testing.T) {
		vm := goja.New()
		runAssert(t, vm, toJSValue(vm, []any{5}), `Array.isArray(v) && v.length === 1 && v[0] === 5`)
	})

	t.Run("multi_string_slice", func(t *testing.T) {
		vm := goja.New()
		runAssert(t, vm, toJSValue(vm, []string{"x", "y", "z"}), `
			Array.isArray(v) &&
			v.length === 3 &&
			JSON.stringify(v) === '["x","y","z"]'
		`)
	})

	t.Run("nested_any_with_nil_and_maps", func(t *testing.T) {
		vm := goja.New()
		in := []any{
			nil,
			map[string]any{
				"nested": 42,
				"inner":  []any{nil, "ok"},
			},
			map[string]string{"k": "val"},
			[]string{"p", "q"},
			7,
		}
		runAssert(t, vm, toJSValue(vm, in), `
			Array.isArray(v) &&
			v.length === 5 &&
			v[0] === null &&
			v[1].nested === 42 &&
			Array.isArray(v[1].inner) &&
			v[1].inner.length === 2 &&
			v[1].inner[0] === null &&
			v[1].inner[1] === "ok" &&
			v[2].k === "val" &&
			Array.isArray(v[3]) &&
			v[3].length === 2 &&
			v[3][0] === "p" &&
			v[3][1] === "q" &&
			v[4] === 7
		`)
	})

	t.Run("map_any_proto_own_data_property_and_standard_methods", func(t *testing.T) {
		vm := goja.New()
		in := map[string]any{
			"__proto__": map[string]any{"injected": 123},
			"k":         "val",
		}
		runAssert(t, vm, toJSValue(vm, in), `
			Object.getPrototypeOf(v) === Object.prototype &&
			Object.prototype.hasOwnProperty.call(v, "__proto__") === true &&
			v["__proto__"].injected === 123 &&
			v.injected === undefined &&
			v.hasOwnProperty("k") === true &&
			v.k === "val" &&
			v.toString() === "[object Object]" &&
			Object.keys(v).sort().join(",") === "__proto__,k" &&
			JSON.stringify(v).indexOf('"__proto__":{"injected":123}') !== -1 &&
			(() => {
				const d = Object.getOwnPropertyDescriptor(v, "__proto__");
				return d && d.writable === true && d.configurable === true && d.enumerable === true;
			})() &&
			(() => {
				v.k = "updated";
				return v.k === "updated" && delete v.k && !v.hasOwnProperty("k");
			})()
		`)
	})

	t.Run("map_string_proto_and_throwing_setter", func(t *testing.T) {
		vm := goja.New()
		if _, err := vm.RunString(`
			Object.defineProperty(Object.prototype, "secret", {
				set() { throw new Error("setter boom"); },
				configurable: true
			});
			Object.defineProperty(Object.prototype, "readonlyKey", {
				get() { return "from-proto"; },
				configurable: true
			});
		`); err != nil {
			t.Fatalf("install prototype accessors: %v", err)
		}
		in := map[string]string{
			"__proto__":   "raw-proto-value",
			"secret":      "kept",
			"readonlyKey": "own-value",
		}
		runAssert(t, vm, toJSValue(vm, in), `
			Object.getPrototypeOf(v) === Object.prototype &&
			Object.prototype.hasOwnProperty.call(v, "__proto__") === true &&
			v["__proto__"] === "raw-proto-value" &&
			Object.prototype.hasOwnProperty.call(v, "secret") === true &&
			v.secret === "kept" &&
			Object.prototype.hasOwnProperty.call(v, "readonlyKey") === true &&
			v.readonlyKey === "own-value" &&
			(() => {
				const d = Object.getOwnPropertyDescriptor(v, "secret");
				return d && d.writable === true && d.configurable === true && d.enumerable === true;
			})()
		`)
	})

	t.Run("map_any_bypasses_throwing_setter_on_object_prototype", func(t *testing.T) {
		vm := goja.New()
		if _, err := vm.RunString(`
			Object.defineProperty(Object.prototype, "trap", {
				set() { throw new Error("setter boom"); },
				configurable: true
			});
		`); err != nil {
			t.Fatalf("install prototype setter: %v", err)
		}
		in := map[string]any{
			"trap":   "ok",
			"nested": map[string]any{"trap": 99},
		}
		runAssert(t, vm, toJSValue(vm, in), `
			Object.prototype.hasOwnProperty.call(v, "trap") === true &&
			v.trap === "ok" &&
			Object.prototype.hasOwnProperty.call(v.nested, "trap") === true &&
			v.nested.trap === 99
		`)
	})
}

func BenchmarkToJSArrayWithProps_Strings2000(b *testing.B) {
	items := make([]string, 2000)
	for i := range items {
		items[i] = fmt.Sprintf("path/to/file_%04d.go", i)
	}
	props := map[string]any{"truncated": false, "total": len(items)}
	vm := goja.New()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = toJSArrayWithProps(vm, items, props)
	}
}

func BenchmarkToJSArrayWithProps_GrepManyHits500(b *testing.B) {
	items := make([]grepManyHit, 500)
	for i := range items {
		items[i] = grepManyHit{
			File: fmt.Sprintf("pkg/mod/file_%03d.go", i),
			Line: i + 1,
			Text: "func example() error { return nil }",
		}
	}
	props := map[string]any{"truncated": false}
	vm := goja.New()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = toJSArrayWithProps(vm, items, props)
	}
}

func BenchmarkToJSValue_Strings1000(b *testing.B) {
	items := make([]string, 1000)
	for i := range items {
		items[i] = fmt.Sprintf("item_%04d", i)
	}
	vm := goja.New()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = toJSValue(vm, items)
	}
}

func BenchmarkToJSArray_GrepManyHits500_IterateJS(b *testing.B) {
	items := make([]grepManyHit, 500)
	for i := range items {
		items[i] = grepManyHit{
			File: fmt.Sprintf("pkg/mod/file_%03d.go", i),
			Line: i + 1,
			Text: "func example() error { return nil }",
		}
	}
	props := map[string]any{"truncated": false}
	vm := goja.New()
	prog := goja.MustCompile("iter.js", `
		(() => {
			let sum = 0;
			for (let i = 0; i < arr.length; i++) {
				const h = arr[i];
				sum += h.line + h.file.length;
			}
			return sum;
		})();
	`, false)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		arr := toJSArrayWithProps(vm, items, props)
		_ = vm.Set("arr", arr)
		_, err := vm.RunProgram(prog)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkToJSArray_GrepManyHits500_RepeatedFiles_IterateJS(b *testing.B) {
	items := make([]grepManyHit, 500)
	for i := range items {
		items[i] = grepManyHit{
			File: fmt.Sprintf("pkg/mod/file_%02d.go", i/50),
			Line: (i % 50) + 1,
			Text: "func example() error { return nil }",
		}
	}
	props := map[string]any{"truncated": false}
	vm := goja.New()
	prog := goja.MustCompile("iter_repeated.js", `
		(() => {
			let sum = 0;
			for (let i = 0; i < arr.length; i++) {
				const h = arr[i];
				sum += h.line + h.file.length;
			}
			return sum;
		})();
	`, false)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		arr := toJSArrayWithProps(vm, items, props)
		_ = vm.Set("arr", arr)
		_, err := vm.RunProgram(prog)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkToJSArray_SymHits500_RepeatedFields_IterateJS(b *testing.B) {
	kinds := []string{"func", "method", "type", "const", "var"}
	receivers := []string{"*Server", "*Client", "*Store", "", ""}
	items := make([]symHit, 500)
	for i := range items {
		items[i] = symHit{
			File:     fmt.Sprintf("pkg/service/file_%02d.go", i%10),
			Name:     fmt.Sprintf("Handler%02d", i%25),
			Kind:     kinds[i%len(kinds)],
			Receiver: receivers[i%len(receivers)],
			Line:     i + 1,
			EndLine:  i + 20,
		}
	}
	props := map[string]any{"truncated": false}
	vm := goja.New()
	prog := goja.MustCompile("iter_sym.js", `
		(() => {
			let sum = 0;
			for (let i = 0; i < arr.length; i++) {
				const s = arr[i];
				sum += s.line + s.endLine + s.file.length + s.kind.length + s.name.length;
			}
			return sum;
		})();
	`, false)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		arr := toJSArrayWithProps(vm, items, props)
		_ = vm.Set("arr", arr)
		_, err := vm.RunProgram(prog)
		if err != nil {
			b.Fatal(err)
		}
	}
}

func TestTypedDynamicArrayOperationsAndCOW(t *testing.T) {
	t.Run("string_array_methods_and_cow_isolation", func(t *testing.T) {
		vm := goja.New()
		orig := []string{"charlie", "alpha", "bravo"}
		arr := toJSArrayWithProps(vm, orig, map[string]any{"truncated": true, "total": 9})
		if err := vm.Set("arr", arr); err != nil {
			t.Fatal(err)
		}
		res, err := vm.RunString(`
			const isArr = Array.isArray(arr);
			const len0 = arr.length;
			const mapped = arr.map(s => s.toUpperCase());
			const filtered = arr.filter(s => s.startsWith("a") || s.startsWith("b"));
			const sliced = arr.slice(1, 3);
			const forOf = [];
			for (const s of arr) forOf.push(s);
			const jsonBefore = JSON.stringify(arr);
			const trunc = arr.truncated;
			const total = arr.total;
			arr.sort();
			arr.push("delta");
			const popped = arr.pop();
			arr[0] = "zulu";
			const jsonAfter = JSON.stringify(arr);
			({
				isArr, len0, mapped, filtered, sliced, forOf,
				jsonBefore, trunc, total, popped, jsonAfter, lenAfter: arr.length
			});
		`)
		if err != nil {
			t.Fatalf("JS error: %v", err)
		}
		m := normalizeExportedResult(res.Export(), 0).(map[string]any)
		if m["isArr"] != true || m["len0"] != int64(3) || m["trunc"] != true || m["total"] != int64(9) {
			t.Fatalf("unexpected metadata/basic fields: %#v", m)
		}
		if m["jsonBefore"] != `["charlie","alpha","bravo"]` {
			t.Fatalf("unexpected jsonBefore: %v", m["jsonBefore"])
		}
		if m["popped"] != "delta" || m["jsonAfter"] != `["zulu","bravo","charlie"]` || m["lenAfter"] != int64(3) {
			t.Fatalf("unexpected post-mutation state: %#v", m)
		}
		// Original Go slice must be completely untouched by JS sort/push/pop/index assignment.
		if !slices.Equal(orig, []string{"charlie", "alpha", "bravo"}) {
			t.Fatalf("COW violated: backing Go slice mutated to %v", orig)
		}
		// Mutated DynamicArray exports as []any with mutated values.
		exported := normalizeExportedResult(arr.Export(), 0)
		mutSlice, ok := exported.([]any)
		if !ok || len(mutSlice) != 3 || mutSlice[0] != "zulu" || mutSlice[1] != "bravo" || mutSlice[2] != "charlie" {
			t.Fatalf("expected mutated []any export, got %#v", exported)
		}
	})

	t.Run("grep_array_metadata_and_direct_unwrap", func(t *testing.T) {
		vm := goja.New()
		hits := []grepHit{
			{File: "a.go", Line: 12, Text: "func Alpha() {}"},
			{File: "b.go", Line: 34, Text: "func Beta() {}"},
		}
		arr := toJSGrepArray(vm, hits, map[string]any{"truncated": false, "skippedLargeFiles": 2})
		if err := vm.Set("arr", arr); err != nil {
			t.Fatal(err)
		}
		res, err := vm.RunString(`
			Array.isArray(arr) &&
			arr.length === 2 &&
			arr.count === 2 &&
			arr.hits === arr &&
			arr.truncated === false &&
			arr.skippedLargeFiles === 2 &&
			Object.keys(arr).join(",") === "0,1" &&
			JSON.stringify(arr) === '[{"file":"a.go","line":12,"text":"func Alpha() {}"},{"file":"b.go","line":34,"text":"func Beta() {}"}]' &&
			arr.slice(0, 1).map(h => h.file + ":" + h.line).join(",") === "a.go:12"
		`)
		if err != nil {
			t.Fatalf("JS error: %v", err)
		}
		if !res.ToBoolean() {
			t.Fatalf("grep array JS assertions failed")
		}
		// Unmutated grep array unwraps directly to []grepHit.
		unwrapped := normalizeExportedResult(arr.Export(), 0)
		gotHits, ok := unwrapped.([]grepHit)
		if !ok || len(gotHits) != 2 || gotHits[0] != hits[0] || gotHits[1] != hits[1] {
			t.Fatalf("expected direct []grepHit unwrap, got %#v", unwrapped)
		}
		// Direct return formatting through formatExecResult preserves compact search rendering.
		formatted := formatExecResult(ExecResult{Result: unwrapped})
		if !strings.Contains(formatted, "a.go:\n12: func Alpha() {}") || !strings.Contains(formatted, "b.go:\n34: func Beta() {}") {
			t.Fatalf("expected compact search formatting for []grepHit, got:\n%s", formatted)
		}
	})

	t.Run("nil_slice_unwraps_as_non_nil_empty_json_array", func(t *testing.T) {
		vm := goja.New()
		var nilStrings []string
		var nilHits []grepHit
		arrS := toJSArrayWithProps(vm, nilStrings, map[string]any{"truncated": false})
		arrH := toJSGrepArray(vm, nilHits, map[string]any{"truncated": false})
		outS := normalizeExportedResult(arrS.Export(), 0)
		outH := normalizeExportedResult(arrH.Export(), 0)
		bS := marshalCompactNoEscape(outS)
		if bS != "[]" {
			t.Fatalf("expected [] for nil []string unwrap, got %q", bS)
		}
		bH := marshalCompactNoEscape(outH)
		if bH != "[]" {
			t.Fatalf("expected [] for nil []grepHit unwrap, got %q", bH)
		}
	})

	t.Run("cycle_detection_on_mutated_dynamic_array_and_struct", func(t *testing.T) {
		vm := goja.New()
		arr := toJSArrayWithProps(vm, []string{"a"}, nil)
		if err := vm.Set("arr", arr); err != nil {
			t.Fatal(err)
		}
		if _, err := vm.RunString(`arr.push(arr);`); err != nil {
			t.Fatalf("JS push cycle error: %v", err)
		}
		out := normalizeExportedResult(arr.Export(), 0)
		sliceOut, ok := out.([]any)
		if !ok || len(sliceOut) != 2 || sliceOut[0] != "a" || sliceOut[1] != "[Circular]" {
			t.Fatalf("expected [a, [Circular]], got %#v", out)
		}

		hits := toJSArrayWithProps(vm, []grepHit{{File: "a.go", Line: 1, Text: "x"}}, nil)
		if err := vm.Set("hits", hits); err != nil {
			t.Fatal(err)
		}
		val, err := vm.RunString(`const h = hits[0]; h.self = h; h;`)
		if err != nil {
			t.Fatalf("JS struct cycle error: %v", err)
		}
		hOut := normalizeExportedResult(val.Export(), 0)
		hm, ok := hOut.(map[string]any)
		if !ok || hm["file"] != "a.go" || hm["self"] != "[Circular]" {
			t.Fatalf("expected mutated struct map with self=[Circular], got %#v", hOut)
		}
	})

	t.Run("all_hot_struct_views_json_and_omitempty", func(t *testing.T) {
		vm := goja.New()
		_ = vm.Set("grepMany", toJSArrayWithProps(vm, []grepManyResult{
			{Pattern: "foo", Count: 1, Hits: []grepManyHit{{File: "a.go", Line: 2, Text: "foo()"}}},
		}, map[string]any{"totalHits": 1, "truncated": false}))
		_ = vm.Set("syms", toJSArrayWithProps(vm, []symHit{
			{File: "a.go", Name: "Foo", Kind: "func", Line: 1, EndLine: 5},
		}, nil))
		_ = vm.Set("callers", toJSArrayWithProps(vm, []*callerEntry{
			{File: "a.go", Caller: "Main", StartLine: 10, EndLine: 20, HitLines: []int{12}, Snippets: []string{"Foo()"}},
		}, nil))
		_ = vm.Set("grepFns", toJSArrayWithProps(vm, []*grepFnEntry{
			{Found: true, File: "a.go", Symbol: "Foo", StartLine: 1, EndLine: 5, HitLines: []int{2}, Text: "func Foo() {}"},
		}, nil))
		_ = vm.Set("readMany", toJSArrayWithProps(vm, []readManyResult{
			{Path: "missing.go", Exists: false, Error: "not found"},
		}, nil))
		_ = vm.Set("zipEntries", toJSArrayWithProps(vm, []zipEntryInfo{
			{Name: "a.txt", Size: 10, CompressedSize: 8, IsDir: false},
		}, map[string]any{"totalEntries": 1, "truncated": false}))
		_ = vm.Set("readFns", toJSArrayWithProps(vm, []readFnResult{
			{Found: false, File: "a.go", Symbol: "Missing", Suggestions: []string{"Foo"}},
		}, nil))
		_ = vm.Set("jobs", toJSArrayWithProps(vm, []JobSummary{
			{ID: 1, Cmd: "true", Running: false, Code: 0, ElapsedMs: 12, Bytes: 0},
			{ID: 2, Cmd: "echo hi", Running: false, Code: 0, ElapsedMs: 15, Bytes: 3, Tail: "hi\n"},
		}, nil))

		res, err := vm.RunString(`
			JSON.stringify(grepMany) === '[{"pattern":"foo","count":1,"hits":[{"file":"a.go","line":2,"text":"foo()"}]}]' &&
			JSON.stringify(syms) === '[{"file":"a.go","name":"Foo","kind":"func","line":1,"endLine":5}]' &&
			JSON.stringify(callers) === '[{"file":"a.go","caller":"Main","startLine":10,"endLine":20,"hitLines":[12],"snippets":["Foo()"]}]' &&
			JSON.stringify(grepFns) === '[{"found":true,"file":"a.go","symbol":"Foo","startLine":1,"endLine":5,"hitLines":[2],"text":"func Foo() {}"}]' &&
			JSON.stringify(readMany) === '[{"path":"missing.go","exists":false,"error":"not found"}]' &&
			JSON.stringify(zipEntries) === '[{"name":"a.txt","size":10,"compressedSize":8,"isDir":false}]' &&
			zipEntries.totalEntries === 1 &&
			JSON.stringify(readFns) === '[{"found":false,"file":"a.go","symbol":"Missing","suggestions":["Foo"]}]' &&
			JSON.stringify(jobs) === '[{"id":1,"cmd":"true","running":false,"code":0,"elapsedMs":12,"bytes":0},{"id":2,"cmd":"echo hi","running":false,"code":0,"elapsedMs":15,"bytes":3,"tail":"hi\\n"}]' &&
			Array.isArray(grepMany[0].hits) &&
			Array.isArray(callers[0].hitLines) &&
			Array.isArray(callers[0].snippets) &&
			Array.isArray(readFns[0].suggestions)
		`)
		if err != nil {
			t.Fatalf("JS error: %v", err)
		}
		if !res.ToBoolean() {
			t.Fatalf("hot struct view JSON/omitempty assertions failed")
		}

		// Direct formatting of string array through formatExecResult.
		strArr := toJSArrayWithProps(vm, []string{"a.go", "b.go"}, map[string]any{"truncated": false})
		strFormatted := formatExecResult(ExecResult{Result: normalizeExportedResult(strArr.Export(), 0)})
		if !strings.Contains(strFormatted, `["a.go","b.go"]`) {
			t.Fatalf("unexpected string array formatting: %s", strFormatted)
		}
	})

	t.Run("lazy_job_summary_and_single_readfn_views_spread_mutate_unwrap", func(t *testing.T) {
		vm := goja.New()
		jobsVal := toJSArrayWithProps(vm, []JobSummary{
			{ID: 7, Cmd: "true", Running: false, Code: 0, ElapsedMs: 5, Bytes: 0},
			{ID: 8, Cmd: "echo ok", Running: true, Code: 0, ElapsedMs: 9, Bytes: 3, Tail: "ok\n"},
		}, nil)
		singleRF := jsReadFnResultVal(vm, readFnResult{
			Found:     true,
			File:      "a.go",
			Symbol:    "Foo",
			StartLine: 1,
			EndLine:   3,
			Text:      "func Foo() {}",
		})
		_ = vm.Set("jobs", jobsVal)
		_ = vm.Set("singleRF", singleRF)

		// Unmutated views unwrap in O(1) to typed Go structs.
		unmutJobs := normalizeExportedResult(jobsVal.Export(), 0)
		if jsSlice, ok := unmutJobs.([]JobSummary); !ok || len(jsSlice) != 2 || jsSlice[0].ID != 7 || jsSlice[1].Tail != "ok\n" {
			t.Fatalf("expected unmutated []JobSummary, got %T (%#v)", unmutJobs, unmutJobs)
		}
		unmutRF := normalizeExportedResult(singleRF.Export(), 0)
		if rfStruct, ok := unmutRF.(readFnResult); !ok || !rfStruct.Found || rfStruct.Symbol != "Foo" {
			t.Fatalf("expected unmutated readFnResult, got %T (%#v)", unmutRF, unmutRF)
		}

		// Keys order, no toJSON, empty tail omitted, spread preserves added properties.
		okVal, err := vm.RunString(`
			const k0 = Object.keys(jobs[0]);
			const k1 = Object.keys(jobs[1]);
			const krf = Object.keys(singleRF);
			const s0 = JSON.parse(JSON.stringify({ ...jobs[0], customTag: "KEEP_ME" }));
			const s1 = JSON.parse(JSON.stringify({ ...jobs[1], customTag: "KEEP_ME" }));
			const srf = JSON.parse(JSON.stringify({ ...singleRF, customTag: "KEEP_ME" }));
			JSON.stringify(k0) === '["id","cmd","running","code","elapsedMs","bytes"]' &&
			JSON.stringify(k1) === '["id","cmd","running","code","elapsedMs","bytes","tail"]' &&
			!("tail" in jobs[0]) && jobs[0].tail === undefined &&
			("tail" in jobs[1]) && jobs[1].tail === "ok\n" &&
			!k0.includes("toJSON") && !k1.includes("toJSON") && !krf.includes("toJSON") &&
			JSON.stringify(krf) === '["found","file","symbol","startLine","endLine","text"]' &&
			s0.customTag === "KEEP_ME" && s0.id === 7 && !("tail" in s0) &&
			s1.customTag === "KEEP_ME" && s1.tail === "ok\n" &&
			srf.customTag === "KEEP_ME" && srf.symbol === "Foo"
		`)
		if err != nil {
			t.Fatalf("JS spread/keys check failed: %v", err)
		}
		if !okVal.ToBoolean() {
			t.Fatalf("lazyJobSummary/lazyReadFnResult keys/spread assertions failed")
		}

		// Mutations (Set + Delete) succeed and normalizeExportedResult exports mutated objects as maps.
		mutJobVal, err := vm.RunString(`
			const j0 = jobs[0];
			j0.customTag = "ADDED";
			j0.cmd = "updated";
			delete j0.bytes;
			j0.tail = "manual";
			const keysAfter = Object.keys(j0);
			if (JSON.stringify(keysAfter) !== '["id","cmd","running","code","elapsedMs","customTag","tail"]') {
				throw new Error("unexpected mutated job keys: " + JSON.stringify(keysAfter));
			}
			const j1 = jobs[1];
			delete j1.tail;
			if ("tail" in j1 || j1.tail !== undefined || Object.keys(j1).includes("tail")) {
				throw new Error("expected deleted tail to be absent");
			}
			j0;
		`)
		if err != nil {
			t.Fatalf("JS job mutation failed: %v", err)
		}
		mutJobOut := normalizeExportedResult(mutJobVal.Export(), 0)
		jm, ok := mutJobOut.(map[string]any)
		if !ok {
			t.Fatalf("expected mutated JobSummary to export as map[string]any, got %T (%#v)", mutJobOut, mutJobOut)
		}
		if jm["customTag"] != "ADDED" || jm["cmd"] != "updated" || jm["tail"] != "manual" {
			t.Fatalf("unexpected mutated job map values: %#v", jm)
		}
		if _, exists := jm["bytes"]; exists {
			t.Fatalf("expected deleted bytes key to be absent from exported map: %#v", jm)
		}

		mutRFVal, err := vm.RunString(`
			singleRF.customTag = "RF_ADDED";
			delete singleRF.text;
			singleRF;
		`)
		if err != nil {
			t.Fatalf("JS readFn mutation failed: %v", err)
		}
		mutRFOut := normalizeExportedResult(mutRFVal.Export(), 0)
		rfm, ok := mutRFOut.(map[string]any)
		if !ok {
			t.Fatalf("expected mutated readFnResult to export as map[string]any, got %T (%#v)", mutRFOut, mutRFOut)
		}
		if rfm["customTag"] != "RF_ADDED" || rfm["symbol"] != "Foo" {
			t.Fatalf("unexpected mutated readFn map values: %#v", rfm)
		}
		if _, exists := rfm["text"]; exists {
			t.Fatalf("expected deleted text key to be absent from exported map: %#v", rfm)
		}
	})
}

func TestIsGitMetadataPathZeroAllocsAndEdgeCases(t *testing.T) {
	sep := string(filepath.Separator)
	cases := []struct {
		path string
		want bool
	}{
		{path: ".git", want: true},
		{path: "./.git", want: true},
		{path: ".git/config", want: true},
		{path: "./.git/config", want: true},
		{path: "sub/.git/hooks/pre-commit", want: true},
		{path: ".GIT/config", want: true},
		{path: "sub/.GiT/HEAD", want: true},
		{path: "/tmp/ws/.git/index", want: true},
		{path: "sub" + sep + ".git/config", want: true},
		{path: "." + sep + ".GIT" + sep + "config", want: true},
		{path: "", want: false},
		{path: ".", want: false},
		{path: "./", want: false},
		{path: ".gitignore", want: false},
		{path: ".github/workflows/ci.yml", want: false},
		{path: ".gitmodules", want: false},
		{path: "repo.git/config", want: false},
		{path: ".git2/config", want: false},
		{path: "src/git.go", want: false},
		{path: "/tmp/ws/pkg/file.go", want: false},
	}

	for _, tc := range cases {
		if got := isGitMetadataPath(tc.path); got != tc.want {
			t.Errorf("isGitMetadataPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}

	allocPaths := []string{
		"/tmp/workspace/internal/pkg/service/handler.go",
		"sub" + sep + ".GIT/hooks/pre-commit",
		"./.github/workflows/ci.yml",
	}
	for _, p := range allocPaths {
		allocs := testing.AllocsPerRun(100, func() {
			_ = isGitMetadataPath(p)
		})
		if allocs != 0 {
			t.Errorf("isGitMetadataPath(%q) allocated %v times per run, want 0", p, allocs)
		}
	}
}

func TestCommitStagedBareGitAndCommonDirRejection(t *testing.T) {
	t.Run("atomic_bare_repo_layout", func(t *testing.T) {
		ws := t.TempDir()
		res := execNoShell(ws, `
			fs.write("bare/HEAD", "ref: refs/heads/main\n");
			fs.write("bare/objects/pack/placeholder", "x");
			fs.write("bare/config", "[core]\n\tbare = true\n");
		`)
		if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
			t.Fatalf("expected allowShell=false rejection for bare repo layout, got: %q", res.Error)
		}
		for _, rel := range []string{"bare/HEAD", "bare/objects/pack/placeholder", "bare/config"} {
			if _, err := os.Stat(filepath.Join(ws, rel)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected %s not to be written to disk, stat err=%v", rel, err)
			}
		}
	})

	t.Run("symlink_swap_hides_bare_repo_layout", func(t *testing.T) {
		ws := t.TempDir()
		dirA := filepath.Join(ws, "dirA")
		dirB := filepath.Join(ws, "dirB")
		mustMkdirAll(t, dirA)
		mustMkdirAll(t, dirB)

		sb := &sandbox{
			root:            ws,
			configuredRoot:  ws,
			atomic:          true,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
		}

		// Stage HEAD in dirA and objects/... in dirB: separate directories pass staging.
		absA, relA, err := sb.resolvePath("dirA/HEAD")
		if err != nil {
			t.Fatalf("resolvePath dirA/HEAD: %v", err)
		}
		if err := sb.stageWrite(absA, relA, []byte("ref: refs/heads/main\n")); err != nil {
			t.Fatalf("stage dirA/HEAD: %v", err)
		}
		absB, relB, err := sb.resolvePath("dirB/objects/pack/placeholder")
		if err != nil {
			t.Fatalf("resolvePath dirB/objects/pack/placeholder: %v", err)
		}
		if err := sb.stageWrite(absB, relB, []byte("x")); err != nil {
			t.Fatalf("stage dirB/objects/pack/placeholder: %v", err)
		}

		// Swap dirA to a symlink pointing to dirB before commitStaged runs.
		if err := os.Remove(dirA); err != nil {
			t.Fatalf("remove dirA: %v", err)
		}
		if err := os.Symlink(dirB, dirA); err != nil {
			t.Fatalf("symlink dirA -> dirB: %v", err)
		}

		err = sb.commitStaged()
		if err == nil || !strings.Contains(err.Error(), "allowShell=false") {
			t.Fatalf("expected commitStaged to reject symlink-swapped bare repo layout, got: %v", err)
		}
		for _, p := range []string{filepath.Join(dirB, "HEAD"), filepath.Join(dirB, "objects", "pack", "placeholder")} {
			if _, serr := os.Stat(p); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("expected %s not to be written to disk, stat err=%v", p, serr)
			}
		}
	})

	t.Run("commondir_bare_repo_layout", func(t *testing.T) {
		ws := t.TempDir()
		mustMkdirAll(t, filepath.Join(ws, "shared", "objects"))

		sb := &sandbox{
			root:            ws,
			configuredRoot:  ws,
			atomic:          true,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
		}

		absHead, relHead, err := sb.resolvePath("wt/HEAD")
		if err != nil {
			t.Fatalf("resolvePath wt/HEAD: %v", err)
		}
		if err := sb.stageWrite(absHead, relHead, []byte("ref: refs/heads/main\n")); err != nil {
			t.Fatalf("stage wt/HEAD: %v", err)
		}
		absCD, relCD, err := sb.resolvePath("wt/commondir")
		if err != nil {
			t.Fatalf("resolvePath wt/commondir: %v", err)
		}
		err = sb.stageWrite(absCD, relCD, []byte("../shared\n"))
		if err == nil {
			err = sb.commitStaged()
		}
		if err == nil || !strings.Contains(err.Error(), "allowShell=false") {
			t.Fatalf("expected allowShell=false rejection for commondir bare layout, got: %v", err)
		}
		for _, rel := range []string{"wt/HEAD", "wt/commondir"} {
			if _, serr := os.Stat(filepath.Join(ws, rel)); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("expected %s not to be written to disk, stat err=%v", rel, serr)
			}
		}
	})

	t.Run("parent_bare_repo_ancestor_walk", func(t *testing.T) {
		parentBare := t.TempDir()
		mustWriteFile(t, filepath.Join(parentBare, "HEAD"), "ref: refs/heads/main\n")
		mustMkdirAll(t, filepath.Join(parentBare, "objects"))
		ws := filepath.Join(parentBare, "hooks")
		mustMkdirAll(t, ws)

		res := execNoShell(ws, `fs.write("pre-commit", "#!/bin/sh\necho pwned\n");`)
		if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
			t.Fatalf("expected ancestor bare repo hook write to be blocked, got: %q", res.Error)
		}
		if _, err := os.Stat(filepath.Join(ws, "pre-commit")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected pre-commit not to be written, stat err=%v", err)
		}
	})
}

func TestPostWriteKnownRegularHint(t *testing.T) {
	t.Run("commondir_still_invalidates_caches_with_hint", func(t *testing.T) {
		globalWorkspaceCommonDirs.reset()
		t.Cleanup(globalWorkspaceCommonDirs.reset)

		ws := t.TempDir()
		subDir := filepath.Join(ws, "a")
		mustMkdirAll(t, subDir)
		commondirPath := filepath.Join(subDir, "commondir")

		s := &sandbox{
			root:           ws,
			realRoot:       ws,
			configuredRoot: ws,
			commonDirDiskCache: map[string]cachedCommonDirRead{
				subDir: {ok: true, data: []byte("..\n")},
			},
			workspaceCommonDirs: &workspaceCommonDirCache{root: ws},
		}
		globalKey := workspaceCommonDirCacheKey{root: ws, scanCap: maxWorkspaceCommonDirScanEntries}
		globalWorkspaceCommonDirs.put(globalKey, workspaceCommonDirCache{root: ws})

		lstatChecked, isSymlink := s.invalidateCommonDirCacheForPathWithHint(commondirPath, true)
		if !lstatChecked || isSymlink {
			t.Fatalf("expected (lstatChecked=true, isSymlink=false), got (%v, %v)", lstatChecked, isSymlink)
		}
		if _, ok := s.commonDirDiskCache[subDir]; ok {
			t.Fatalf("expected commonDirDiskCache entry for %q to be deleted", subDir)
		}
		if s.workspaceCommonDirs != nil {
			t.Fatalf("expected workspaceCommonDirs to be invalidated for commondir write")
		}
		if _, _, size := globalWorkspaceCommonDirs.stats(); size != 0 {
			t.Fatalf("expected globalWorkspaceCommonDirs to be invalidated, got size=%d", size)
		}

		// Re-populate caches and verify indexCommittedPathWithHint(..., true) also invalidates commondir caches.
		s.commonDirDiskCache[subDir] = cachedCommonDirRead{ok: true, data: []byte("..\n")}
		s.workspaceCommonDirs = &workspaceCommonDirCache{root: ws}
		globalWorkspaceCommonDirs.put(globalKey, workspaceCommonDirCache{root: ws})

		s.indexCommittedPathWithHint(commondirPath, true)
		if !s.committedCommonDirs[subDir] {
			t.Fatalf("expected committedCommonDirs[%q] to be recorded", subDir)
		}
		if _, ok := s.commonDirDiskCache[subDir]; ok {
			t.Fatalf("expected commonDirDiskCache entry for %q to be deleted by indexCommittedPathWithHint", subDir)
		}
		if s.workspaceCommonDirs != nil {
			t.Fatalf("expected workspaceCommonDirs to be invalidated by indexCommittedPathWithHint")
		}
		if _, _, size := globalWorkspaceCommonDirs.stats(); size != 0 {
			t.Fatalf("expected globalWorkspaceCommonDirs to be invalidated by indexCommittedPathWithHint, got size=%d", size)
		}
	})

	t.Run("git_metadata_write_still_invalidates_git_validation_with_hint", func(t *testing.T) {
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
			t.Fatalf("warm-up failed: %v", err)
		}
		if _, _, _, size := globalGitValidation.stats(); size != 1 {
			t.Fatalf("expected global git validation cache size=1, got %d", size)
		}

		// Ordinary non-git regular file with knownRegular=true preserves both caches.
		s.afterWriteResolvedFileWithHint(filepath.Join(ws, "regular.txt"), []byte("ok\n"), true)
		if _, _, _, size := globalGitValidation.stats(); size != 1 {
			t.Fatalf("expected global git validation cache preserved for ordinary file, got size=%d", size)
		}
		if len(s.gitValidationCache) != 1 {
			t.Fatalf("expected local gitValidationCache preserved for ordinary file, got %d", len(s.gitValidationCache))
		}

		// Git metadata write with knownRegular=true still invalidates both caches.
		s.afterWriteResolvedFileWithHint(filepath.Join(ws, ".git", "config"), []byte("[core]\n\tbare = false\n"), true)
		if _, _, _, size := globalGitValidation.stats(); size != 0 {
			t.Fatalf("expected global git validation cache invalidated for .git/config write, got size=%d", size)
		}
		if len(s.gitValidationCache) != 0 {
			t.Fatalf("expected local gitValidationCache invalidated for .git/config write, got %d", len(s.gitValidationCache))
		}
	})

	t.Run("known_regular_skips_lstat_for_non_commondir", func(t *testing.T) {
		globalWorkspaceCommonDirs.reset()
		t.Cleanup(globalWorkspaceCommonDirs.reset)

		ws := t.TempDir()
		cleanRegular := filepath.Clean(filepath.Join(ws, "regular.go"))
		mustWriteFile(t, cleanRegular, "package p\n")

		s := &sandbox{
			root:               ws,
			realRoot:           ws,
			configuredRoot:     ws,
			commonDirDiskCache: map[string]cachedCommonDirRead{},
		}

		allocs := testing.AllocsPerRun(100, func() {
			lstatChecked, isSymlink := s.invalidateCommonDirCacheForPathWithHint(cleanRegular, true)
			if !lstatChecked || isSymlink {
				t.Fatalf("unexpected hint result: (%v, %v)", lstatChecked, isSymlink)
			}
			s.indexCommittedPathWithHint(cleanRegular, true)
		})
		if allocs != 0 {
			t.Fatalf("expected 0 allocs when knownRegular=true skips os.Lstat, got %v", allocs)
		}
	})
}

func TestFSEditLinesByteSpliceBehavior(t *testing.T) {
	refEditLines := func(oldText string, startLine, endLine int, replacement string) string {
		lines := strings.Split(oldText, "\n")
		var repLines []string
		if replacement != "" {
			repLines = strings.Split(replacement, "\n")
		}
		newLines := make([]string, 0, len(lines)-(endLine-startLine+1)+len(repLines))
		newLines = append(newLines, lines[:startLine-1]...)
		newLines = append(newLines, repLines...)
		newLines = append(newLines, lines[endLine:]...)
		return strings.Join(newLines, "\n")
	}

	t.Run("valid_edits_and_deletions", func(t *testing.T) {
		tests := []struct {
			name        string
			initial     string
			startLine   int
			endLine     int
			replacement string
			expectStart string
			expectEnd   string
			want        string
			wantChanged bool
		}{
			{
				name:        "single_line_replace_start",
				initial:     "a\nb\nc",
				startLine:   1,
				endLine:     1,
				replacement: "A",
				expectStart: "a",
				expectEnd:   "a",
				want:        "A\nb\nc",
				wantChanged: true,
			},
			{
				name:        "single_line_replace_middle",
				initial:     "a\nb\nc",
				startLine:   2,
				endLine:     2,
				replacement: "B",
				want:        "a\nB\nc",
				wantChanged: true,
			},
			{
				name:        "single_line_replace_end",
				initial:     "a\nb\nc",
				startLine:   3,
				endLine:     3,
				replacement: "C",
				want:        "a\nb\nC",
				wantChanged: true,
			},
			{
				name:        "single_line_expand_multiline",
				initial:     "a\nb\nc\n",
				startLine:   2,
				endLine:     2,
				replacement: "b1\nb2\nb3",
				want:        "a\nb1\nb2\nb3\nc\n",
				wantChanged: true,
			},
			{
				name:        "multiline_replace_shrink",
				initial:     "l1\nl2\nl3\nl4\n",
				startLine:   2,
				endLine:     4,
				replacement: "merged",
				expectStart: "l2",
				expectEnd:   "l4",
				want:        "l1\nmerged\n",
				wantChanged: true,
			},
			{
				name:        "delete_start_line",
				initial:     "a\nb\nc",
				startLine:   1,
				endLine:     1,
				replacement: "",
				want:        "b\nc",
				wantChanged: true,
			},
			{
				name:        "delete_middle_lines",
				initial:     "a\nb\nc\nd",
				startLine:   2,
				endLine:     3,
				replacement: "",
				want:        "a\nd",
				wantChanged: true,
			},
			{
				name:        "delete_end_line_no_trailing_nl",
				initial:     "a\nb\nc",
				startLine:   3,
				endLine:     3,
				replacement: "",
				want:        "a\nb",
				wantChanged: true,
			},
			{
				name:        "delete_full_file_no_trailing_nl",
				initial:     "a\nb\nc",
				startLine:   1,
				endLine:     3,
				replacement: "",
				want:        "",
				wantChanged: true,
			},
			{
				name:        "delete_single_line_file",
				initial:     "only",
				startLine:   1,
				endLine:     1,
				replacement: "",
				want:        "",
				wantChanged: true,
			},
			{
				name:        "trailing_nl_delete_middle",
				initial:     "a\nb\n",
				startLine:   2,
				endLine:     2,
				replacement: "",
				want:        "a\n",
				wantChanged: true,
			},
			{
				name:        "trailing_nl_delete_trailing_empty_line",
				initial:     "a\nb\n",
				startLine:   3,
				endLine:     3,
				replacement: "",
				want:        "a\nb",
				wantChanged: true,
			},
			{
				name:        "trailing_nl_delete_all_lines",
				initial:     "a\nb\n",
				startLine:   1,
				endLine:     3,
				replacement: "",
				want:        "",
				wantChanged: true,
			},
			{
				name:        "trailing_nl_replace_trailing_empty_line",
				initial:     "a\nb\n",
				startLine:   3,
				endLine:     3,
				replacement: "c",
				want:        "a\nb\nc",
				wantChanged: true,
			},
			{
				name:        "single_newline_delete_line1",
				initial:     "\n",
				startLine:   1,
				endLine:     1,
				replacement: "",
				want:        "",
				wantChanged: true,
			},
			{
				name:        "empty_file_replace_line1",
				initial:     "",
				startLine:   1,
				endLine:     1,
				replacement: "first",
				want:        "first",
				wantChanged: true,
			},
			{
				name:        "empty_file_delete_line1_noop",
				initial:     "",
				startLine:   1,
				endLine:     1,
				replacement: "",
				want:        "",
				wantChanged: false,
			},
			{
				name:        "noop_identical_single_line",
				initial:     "a\nb\nc\n",
				startLine:   2,
				endLine:     2,
				replacement: "b",
				want:        "a\nb\nc\n",
				wantChanged: false,
			},
			{
				name:        "noop_identical_multiline",
				initial:     "a\nb\nc\n",
				startLine:   1,
				endLine:     3,
				replacement: "a\nb\nc",
				want:        "a\nb\nc\n",
				wantChanged: false,
			},
			{
				name:        "crlf_preserved_on_untouched_lines_replace",
				initial:     "a\r\nb\r\nc\r\n",
				startLine:   2,
				endLine:     2,
				replacement: "B\r",
				expectStart: "b",
				expectEnd:   "b",
				want:        "a\r\nB\r\nc\r\n",
				wantChanged: true,
			},
			{
				name:        "crlf_preserved_on_untouched_lines_delete",
				initial:     "a\r\nb\r\nc\r\n",
				startLine:   2,
				endLine:     2,
				replacement: "",
				want:        "a\r\nc\r\n",
				wantChanged: true,
			},
		}

		allowShell := false
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				if ref := refEditLines(tc.initial, tc.startLine, tc.endLine, tc.replacement); ref != tc.want {
					t.Fatalf("test fixture bug: ref=%q != want=%q", ref, tc.want)
				}
				ws := t.TempDir()
				target := filepath.Join(ws, "sample.txt")
				mustWriteFile(t, target, tc.initial)

				code := fmt.Sprintf(
					`fs.editLines("sample.txt", %d, %d, %q, { expectStart: %q, expectEnd: %q });`,
					tc.startLine, tc.endLine, tc.replacement, tc.expectStart, tc.expectEnd,
				)
				res := runCodeExec(ExecRequest{
					Cwd:        ws,
					AllowShell: &allowShell,
					Code:       code,
				})
				if res.Error != "" {
					t.Fatalf("runCodeExec failed: %s", res.Error)
				}
				gotMap, ok := res.Result.(map[string]any)
				if !ok {
					t.Fatalf("expected map result, got %T (%v)", res.Result, res.Result)
				}
				if gotMap["ok"] != true {
					t.Fatalf("expected ok=true, got %+v", gotMap)
				}
				if gotMap["changed"] != tc.wantChanged {
					t.Fatalf("expected changed=%v, got %+v", tc.wantChanged, gotMap)
				}
				if tc.wantChanged {
					if len(res.EditedFiles) != 1 {
						t.Fatalf("expected 1 edited file, got %v", res.EditedFiles)
					}
				} else if len(res.EditedFiles) != 0 {
					t.Fatalf("expected 0 edited files on no-op, got %v", res.EditedFiles)
				}
				gotDisk := string(mustReadFile(t, target))
				if gotDisk != tc.want {
					t.Fatalf("file content mismatch:\ngot:  %q\nwant: %q", gotDisk, tc.want)
				}
			})
		}
	})

	t.Run("error_cases_and_soft_mode", func(t *testing.T) {
		tests := []struct {
			name        string
			initial     string
			startLine   int
			endLine     int
			replacement string
			expectStart string
			expectEnd   string
			wantErr     string
		}{
			{
				name:        "end_before_start",
				initial:     "a\nb\n",
				startLine:   2,
				endLine:     1,
				replacement: "x",
				wantErr:     "fs.editLines: invalid line range 2..1 for sample.txt (3 lines)",
			},
			{
				name:        "end_exceeds_lines",
				initial:     "a\nb\n",
				startLine:   1,
				endLine:     4,
				replacement: "x",
				wantErr:     "fs.editLines: invalid line range 1..4 for sample.txt (3 lines)",
			},
			{
				name:        "empty_file_line2_out_of_range",
				initial:     "",
				startLine:   2,
				endLine:     2,
				replacement: "x",
				wantErr:     "fs.editLines: invalid line range 2..2 for sample.txt (1 lines)",
			},
			{
				name:        "expectStart_mismatch_trims_whitespace_and_cr",
				initial:     "  alpha \r\nbeta\r\n",
				startLine:   1,
				endLine:     2,
				replacement: "x",
				expectStart: "NOPE",
				wantErr:     `fs.editLines: line 1 in sample.txt does not contain expectStart "NOPE" (got "alpha")`,
			},
			{
				name:        "expectEnd_mismatch_trims_whitespace_and_cr",
				initial:     "alpha\r\n\tbeta  \r\n",
				startLine:   1,
				endLine:     2,
				replacement: "x",
				expectStart: "alpha",
				expectEnd:   "MISSING",
				wantErr:     `fs.editLines: line 2 in sample.txt does not contain expectEnd "MISSING" (got "beta")`,
			},
		}

		allowShell := false
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				ws := t.TempDir()
				target := filepath.Join(ws, "sample.txt")
				mustWriteFile(t, target, tc.initial)

				// Soft mode returns structured error without modifying the file.
				softCode := fmt.Sprintf(
					`fs.editLines("sample.txt", %d, %d, %q, { expectStart: %q, expectEnd: %q, soft: true });`,
					tc.startLine, tc.endLine, tc.replacement, tc.expectStart, tc.expectEnd,
				)
				softRes := runCodeExec(ExecRequest{
					Cwd:        ws,
					AllowShell: &allowShell,
					Code:       softCode,
				})
				if softRes.Error != "" {
					t.Fatalf("soft mode should not fail execution, got: %s", softRes.Error)
				}
				m, ok := softRes.Result.(map[string]any)
				if !ok {
					t.Fatalf("expected map result, got %T (%v)", softRes.Result, softRes.Result)
				}
				if m["ok"] != false || m["changed"] != false || m["error"] != tc.wantErr {
					t.Fatalf("unexpected soft payload:\ngot:  %+v\nwant error: %q", m, tc.wantErr)
				}
				if len(softRes.EditedFiles) != 0 {
					t.Fatalf("expected no edited files on soft error, got %v", softRes.EditedFiles)
				}
				if gotDisk := string(mustReadFile(t, target)); gotDisk != tc.initial {
					t.Fatalf("file modified on soft error: got %q, want %q", gotDisk, tc.initial)
				}

				// Hard mode throws with the same message.
				hardCode := fmt.Sprintf(
					`fs.editLines("sample.txt", %d, %d, %q, { expectStart: %q, expectEnd: %q });`,
					tc.startLine, tc.endLine, tc.replacement, tc.expectStart, tc.expectEnd,
				)
				hardRes := runCodeExec(ExecRequest{
					Cwd:        ws,
					AllowShell: &allowShell,
					Code:       hardCode,
				})
				if !strings.Contains(hardRes.Error, tc.wantErr) {
					t.Fatalf("expected hard error containing %q, got %q", tc.wantErr, hardRes.Error)
				}
			})
		}
	})
}

func TestBareGitMetadataWriteClampsToBoundaryRoot(t *testing.T) {
	t.Run("stops_at_boundary_and_ignores_unrelated_commondir_above", func(t *testing.T) {
		outer := t.TempDir()
		ws := filepath.Join(outer, "ws")
		hooksDir := filepath.Join(ws, "src", "hooks")
		mustMkdirAll(t, hooksDir)

		// Plant a valid bare-repo + commondir layout strictly ABOVE boundaryRoot.
		outerCommon := filepath.Join(outer, "outer-common")
		mustMkdirAll(t, filepath.Join(outerCommon, "objects"))
		mustMkdirAll(t, filepath.Join(outerCommon, "refs"))
		mustWriteFile(t, filepath.Join(outer, "HEAD"), "ref: refs/heads/main\n")
		mustWriteFile(t, filepath.Join(outer, "commondir"), "outer-common\n")

		realWS, err := filepath.EvalSymlinks(ws)
		if err != nil {
			t.Fatal(err)
		}
		s := &sandbox{
			root:           ws,
			realRoot:       realWS,
			configuredRoot: ws,
			allowShell:     false,
		}

		// Writing inside ws should NOT walk above ws or probe outer/commondir.
		target := filepath.Join(realWS, "src", "hooks", "useAuth.ts")
		if s.isBareGitMetadataWrite(target) {
			t.Fatalf("expected write to %q to be allowed when bare layout is strictly above boundaryRoot", target)
		}
		for cachedDir := range s.commonDirDiskCache {
			if !safepath.IsWithinRoot(realWS, cachedDir) {
				t.Fatalf("expected zero commondir probes strictly above boundaryRoot %q, found cached entry %q", realWS, cachedDir)
			}
		}
		if _, probedOuter := s.commonDirDiskCache[filepath.Clean(outer)]; probedOuter {
			t.Fatalf("expected outer directory %q not to be probed", outer)
		}

		// Even a file named "config" directly under ws must not walk above ws.
		if s.isBareGitMetadataWrite(filepath.Join(realWS, "config")) {
			t.Fatalf("expected write to ws/config to be allowed when HEAD/commondir are strictly above boundaryRoot")
		}
		for cachedDir := range s.commonDirDiskCache {
			if !safepath.IsWithinRoot(realWS, cachedDir) {
				t.Fatalf("expected zero commondir probes strictly above boundaryRoot %q after ws/config check, found %q", realWS, cachedDir)
			}
		}
	})

	t.Run("blocks_bare_repo_and_commondir_rooted_directly_at_boundaryRoot", func(t *testing.T) {
		// Case 1: bare repo rooted directly at boundaryRoot.
		wsBare := t.TempDir()
		mustMkdirAll(t, filepath.Join(wsBare, "objects"))
		mustMkdirAll(t, filepath.Join(wsBare, "refs"))
		mustWriteFile(t, filepath.Join(wsBare, "HEAD"), "ref: refs/heads/main\n")
		realBare, err := filepath.EvalSymlinks(wsBare)
		if err != nil {
			t.Fatal(err)
		}
		sBare := &sandbox{
			root:           wsBare,
			realRoot:       realBare,
			configuredRoot: wsBare,
			allowShell:     false,
		}
		for _, rel := range []string{"config", "HEAD", "commondir", "hooks/pre-commit", "info/exclude", "objects/pack/x", "refs/heads/main"} {
			abs := filepath.Join(realBare, filepath.FromSlash(rel))
			if !sBare.isBareGitMetadataWrite(abs) {
				t.Fatalf("expected write to %q in bare repo rooted at boundaryRoot to be blocked", rel)
			}
		}

		// Case 2: commondir rooted directly at boundaryRoot pointing to child common dir.
		wsWorktree := t.TempDir()
		mustMkdirAll(t, filepath.Join(wsWorktree, "common", "objects"))
		mustMkdirAll(t, filepath.Join(wsWorktree, "common", "refs"))
		mustWriteFile(t, filepath.Join(wsWorktree, "HEAD"), "ref: refs/heads/main\n")
		mustWriteFile(t, filepath.Join(wsWorktree, "commondir"), "common\n")
		realWT, err := filepath.EvalSymlinks(wsWorktree)
		if err != nil {
			t.Fatal(err)
		}
		sWT := &sandbox{
			root:           wsWorktree,
			realRoot:       realWT,
			configuredRoot: wsWorktree,
			allowShell:     false,
		}
		for _, rel := range []string{"config", "commondir", "HEAD", "common/config", "common/hooks/pre-commit"} {
			abs := filepath.Join(realWT, filepath.FromSlash(rel))
			if !sWT.isBareGitMetadataWrite(abs) {
				t.Fatalf("expected write to %q with commondir rooted at boundaryRoot to be blocked", rel)
			}
		}
	})

	t.Run("fails_closed_when_boundary_empty_or_target_outside_boundary", func(t *testing.T) {
		outer := t.TempDir()
		mustMkdirAll(t, filepath.Join(outer, "objects"))
		mustWriteFile(t, filepath.Join(outer, "HEAD"), "ref: refs/heads/main\n")
		target := filepath.Join(outer, "hooks", "pre-commit")

		// Empty boundaryRoot walks to / and blocks.
		sEmpty := &sandbox{allowShell: false}
		if !sEmpty.isBareGitMetadataWrite(target) {
			t.Fatalf("expected empty boundaryRoot to fail closed and block %q", target)
		}

		// Target outside configured boundaryRoot walks to / and blocks.
		otherWS := t.TempDir()
		sOutside := &sandbox{
			root:           otherWS,
			realRoot:       otherWS,
			configuredRoot: otherWS,
			allowShell:     false,
		}
		if !sOutside.isBareGitMetadataWrite(target) {
			t.Fatalf("expected target outside boundaryRoot to fail closed and block %q", target)
		}
	})
}

func TestCommonDirEntriesDiskCacheInvalidation(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, s *sandbox, commonDir string)
	}{
		{
			name: "objects_dir_created_via_write",
			setup: func(t *testing.T, s *sandbox, commonDir string) {
				objFile := filepath.Join(commonDir, "objects", "marker")
				if err := s.writeResolvedFile(objFile, []byte("1")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "refs_dir_created_via_write",
			setup: func(t *testing.T, s *sandbox, commonDir string) {
				refFile := filepath.Join(commonDir, "refs", "heads", "main")
				if err := s.writeResolvedFile(refFile, []byte("0000\n")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "reftable_dir_created_via_write",
			setup: func(t *testing.T, s *sandbox, commonDir string) {
				rtFile := filepath.Join(commonDir, "reftable", "tables.list")
				if err := s.writeResolvedFile(rtFile, []byte("table\n")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "config_file_created_via_write",
			setup: func(t *testing.T, s *sandbox, commonDir string) {
				cfgFile := filepath.Join(commonDir, "config")
				if err := s.writeResolvedFile(cfgFile, []byte("[core]\n")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlink_created_and_invalidated",
			setup: func(t *testing.T, s *sandbox, commonDir string) {
				targetObj := filepath.Join(filepath.Dir(commonDir), "real-objects")
				mustMkdirAll(t, targetObj)
				linkPath := filepath.Join(commonDir, "objects")
				if err := os.Symlink(targetObj, linkPath); err != nil {
					t.Skipf("symlink creation unsupported: %v", err)
				}
				s.afterWriteResolvedFileWithHint(linkPath, nil, false)
			},
		},
		{
			name: "invalidateCommittedData_clears_cache",
			setup: func(t *testing.T, s *sandbox, commonDir string) {
				mustMkdirAll(t, filepath.Join(commonDir, "objects"))
				s.invalidateCommittedData()
			},
		},
		{
			name: "disableCommittedData_clears_and_bypasses_cache",
			setup: func(t *testing.T, s *sandbox, commonDir string) {
				s.disableCommittedData()
				mustMkdirAll(t, filepath.Join(commonDir, "objects"))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			realWS, err := filepath.EvalSymlinks(ws)
			if err != nil {
				t.Fatal(err)
			}
			commonDir := filepath.Join(realWS, "common")
			mustMkdirAll(t, filepath.Join(commonDir, "hooks"))

			s := &sandbox{
				root:            realWS,
				realRoot:        realWS,
				configuredRoot:  realWS,
				allowShell:      false,
				originals:       make(map[string]origFileSnap),
				absByRel:        make(map[string]string),
				committedOnDisk: make(map[string]bool),
				staged:          make(map[string][]byte),
				netDiffCache:    make(map[string]cachedNetDiff),
			}

			// Prime negative cache entry for commonDir via hooks write check.
			if s.isBareGitMetadataWrite(filepath.Join(commonDir, "hooks", "useAuth.ts")) {
				t.Fatalf("expected hooks write to be allowed before git common entries exist")
			}
			cached, hit := s.commonDirEntriesDiskCache[commonDir]
			if !hit || cached {
				t.Fatalf("expected negative commonDirEntriesDiskCache entry for %q, got hit=%v val=%v", commonDir, hit, cached)
			}

			// Writing an unrelated regular file must preserve the cache entry.
			if err := s.writeResolvedFile(filepath.Join(commonDir, "notes.txt"), []byte("hello\n")); err != nil {
				t.Fatal(err)
			}
			if cached, hit := s.commonDirEntriesDiskCache[commonDir]; !hit || cached {
				t.Fatalf("expected unrelated write to preserve commonDirEntriesDiskCache entry")
			}

			// Apply the mutating operation and confirm cache invalidation / fresh read.
			tc.setup(t, s, commonDir)
			if s.commonDirEntriesDiskCache != nil {
				if _, stillHit := s.commonDirEntriesDiskCache[commonDir]; stillHit {
					t.Fatalf("expected commonDirEntriesDiskCache entry for %q to be invalidated", commonDir)
				}
			}
			if !s.dirHasGitCommonEntriesOnDiskCached(commonDir) {
				t.Fatalf("expected dirHasGitCommonEntriesOnDiskCached(%q) to return true after mutation", commonDir)
			}
		})
	}
}

func TestPreviewFSEditTarget(t *testing.T) {
	refPreview := func(s string) string {
		clean := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\\n"))
		r := []rune(clean)
		if len(r) > 40 {
			return string(r[:40]) + "..."
		}
		return clean
	}

	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "empty", input: "", want: ""},
		{name: "whitespace_only", input: " \t\r\v\f\u00a0\u2003 ", want: ""},
		{name: "short_single_line", input: "  hello world  ", want: "hello world"},
		{name: "exact_40_ascii", input: strings.Repeat("a", 40), want: strings.Repeat("a", 40)},
		{name: "41_ascii", input: strings.Repeat("a", 41), want: strings.Repeat("a", 40) + "..."},
		{name: "exact_40_multibyte", input: strings.Repeat("é", 40), want: strings.Repeat("é", 40)},
		{name: "41_multibyte", input: strings.Repeat("😀", 41), want: strings.Repeat("😀", 40) + "..."},
		{name: "38_plus_lf_fits_40", input: strings.Repeat("a", 38) + "\n", want: strings.Repeat("a", 38) + `\n`},
		{name: "38_plus_crlf_fits_40", input: strings.Repeat("a", 38) + "\r\n", want: strings.Repeat("a", 38) + `\n`},
		{name: "38_plus_lf_plus_char", input: strings.Repeat("a", 38) + "\nb", want: strings.Repeat("a", 38) + `\n...`},
		{name: "39_plus_lf_splits_escape", input: strings.Repeat("a", 39) + "\n", want: strings.Repeat("a", 39) + `\...`},
		{name: "39_plus_crlf_splits_escape", input: strings.Repeat("a", 39) + "\r\n", want: strings.Repeat("a", 39) + `\...`},
		{name: "40_plus_lf", input: strings.Repeat("a", 40) + "\n", want: strings.Repeat("a", 40) + "..."},
		{name: "40_plus_crlf", input: strings.Repeat("a", 40) + "\r\n", want: strings.Repeat("a", 40) + "..."},
		{name: "leading_lf_preserved", input: "  \t\nfoo\n  ", want: `\nfoo\n`},
		{name: "leading_crlf_preserved", input: " \t\r\nfoo\r\n\t ", want: `\nfoo\n`},
		{name: "bare_cr_trimmed_and_middle_preserved", input: "\r\ra\rb\r\r", want: "a\rb"},
		{name: "double_cr_lf_leading", input: "\r\r\nfoo", want: `\nfoo`},
		{name: "double_cr_lf_middle", input: "a\r\r\nb", want: "a\r\\nb"},
		{name: "crlf_followed_by_trailing_cr", input: "foo\r\n\r", want: `foo\n`},
		{name: "unicode_space_around_lf", input: "\u00a0\u2003\nbar\u2003\u00a0", want: `\nbar`},
		{name: "large_multiline", input: strings.Repeat("line content with words\r\n", 10000), want: refPreview(strings.Repeat("line content with words\r\n", 10000))},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := previewFSEditTarget(tc.input)
			if got != tc.want {
				t.Fatalf("previewFSEditTarget(%q) = %q, want %q", tc.input, got, tc.want)
			}
			if ref := refPreview(tc.input); got != ref {
				t.Fatalf("previewFSEditTarget(%q) = %q, differs from reference %q", tc.input, got, ref)
			}
		})
	}
}

func TestPreviewFSEditTargetBoundedAllocs(t *testing.T) {
	largeTarget := strings.Repeat("line 01234567890123456789\r\n", 10000)

	allocs := testing.AllocsPerRun(50, func() {
		got := previewFSEditTarget(largeTarget)
		if len(got) == 0 {
			t.Fatal("empty preview")
		}
	})
	if allocs > 2 {
		t.Fatalf("previewFSEditTarget on large target allocated %.1f times/op, want <= 2", allocs)
	}

	// Verify skipped optional edit does not eagerly build a preview for a large target.
	haystack := []byte("unrelated file content\n")
	spec := fsEditSpec{
		target:      largeTarget,
		replacement: "x",
		opts:        fsEditOpts{optional: true},
	}
	optAllocs := testing.AllocsPerRun(50, func() {
		_, _, applied, fail := applyFSEditSpec(haystack, "file.txt", 0, spec, false, "fs.edit")
		if applied || fail != nil {
			t.Fatalf("expected skipped optional edit, got applied=%v fail=%v", applied, fail)
		}
	})
	if optAllocs > 2 {
		t.Fatalf("skipped optional applyFSEditSpec allocated %.1f times/op, want <= 2", optAllocs)
	}
}

func TestFSJSONNull(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "null.json"), []byte("null"), 0o644); err != nil {
		t.Fatalf("write null.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nested.json"), []byte(`{"a":null,"b":[null,3]}`), 0o644); err != nil {
		t.Fatalf("write nested.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{bad"), 0o644); err != nil {
		t.Fatalf("write bad.json: %v", err)
	}

	res := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var v = fs.json("null.json");
var nested = fs.json("nested.json");
var badErr = "";
try {
  fs.json("bad.json");
} catch (e) {
  badErr = String(e);
}
JSON.stringify({
  isNull: v === null,
  isUndef: v === undefined,
  nestedNull: nested.a === null && nested.b[0] === null && nested.b[1] === 3,
  badErrOk: badErr.indexOf("fs.json: invalid JSON in") !== -1
});
`,
	})
	if res.Error != "" {
		t.Fatalf("fs.json() test failed: %s", res.Error)
	}
	want := `{"isNull":true,"isUndef":false,"nestedNull":true,"badErrOk":true}`
	if res.Result != want {
		t.Fatalf("got %#v, want %s", res.Result, want)
	}
}

func TestFSJSONProtoOwnProperty(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "proto.json"), []byte(`{"__proto__":{"injected":123},"ok":true}`), 0o644); err != nil {
		t.Fatalf("write proto.json: %v", err)
	}

	res := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var obj = fs.json("proto.json");
JSON.stringify({
  sameProto: Object.getPrototypeOf(obj) === Object.prototype,
  ownProto: Object.prototype.hasOwnProperty.call(obj, "__proto__"),
  injectedUndef: obj.injected === undefined,
  nestedInjected: obj["__proto__"].injected,
  ok: obj.ok,
  hasOwnOk: obj.hasOwnProperty("ok"),
  keys: Object.keys(obj).sort().join(",")
});
`,
	})
	if res.Error != "" {
		t.Fatalf("fs.json() __proto__ test failed: %s", res.Error)
	}
	want := `{"sameProto":true,"ownProto":true,"injectedUndef":true,"nestedInjected":123,"ok":true,"hasOwnOk":true,"keys":"__proto__,ok"}`
	if res.Result != want {
		t.Fatalf("got %#v, want %s", res.Result, want)
	}
}

func TestPersistentSessionPrototypeSetterDoesNotDropKeys(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "data.json"), []byte(`{"trap":"from-json","readonlyKey":"json-own","__proto__":{"p":1}}`), 0o644); err != nil {
		t.Fatalf("write data.json: %v", err)
	}
	sessionID := fmt.Sprintf("proto-setter-session-%d", time.Now().UnixNano())

	// Turn 1: install throwing setters and a read-only accessor on Object.prototype.
	res1 := runCodeExec(ExecRequest{
		Cwd:       dir,
		SessionId: sessionID,
		Code: `
Object.defineProperty(Object.prototype, "trap", {
  set() { throw new Error("trap setter boom"); },
  configurable: true
});
Object.defineProperty(Object.prototype, "out.txt", {
  set() { throw new Error("file setter boom"); },
  configurable: true
});
Object.defineProperty(Object.prototype, "readonlyKey", {
  get() { return "from-proto"; },
  configurable: true
});
"turn1-ok";
`,
	})
	if res1.Error != "" {
		t.Fatalf("turn 1 failed: %s", res1.Error)
	}

	// Turn 2: pass vars, files, and read fs.json() in the same persistent session.
	res2 := runCodeExec(ExecRequest{
		Cwd:       dir,
		SessionId: sessionID,
		Vars: map[string]any{
			"trap":        "var-kept",
			"readonlyKey": "var-own",
			"__proto__":   map[string]any{"injected": 42},
		},
		Files: map[string]string{
			"out.txt": "hello-file",
		},
		Code: `
var j = fs.json("data.json");
JSON.stringify({
  varTrap: vars.trap,
  varTrapOwn: Object.prototype.hasOwnProperty.call(vars, "trap"),
  varReadonly: vars.readonlyKey,
  varSameProto: Object.getPrototypeOf(vars) === Object.prototype,
  varOwnProto: Object.prototype.hasOwnProperty.call(vars, "__proto__"),
  varInjectedUndef: vars.injected === undefined,
  fileVal: files["out.txt"],
  fileOwn: Object.prototype.hasOwnProperty.call(files, "out.txt"),
  fileSameProto: Object.getPrototypeOf(files) === Object.prototype,
  jsonTrap: j.trap,
  jsonTrapOwn: Object.prototype.hasOwnProperty.call(j, "trap"),
  jsonReadonly: j.readonlyKey,
  jsonSameProto: Object.getPrototypeOf(j) === Object.prototype,
  jsonOwnProto: Object.prototype.hasOwnProperty.call(j, "__proto__"),
  jsonPUndef: j.p === undefined
});
`,
	})
	if res2.Error != "" {
		t.Fatalf("turn 2 failed: %s", res2.Error)
	}
	want := `{"varTrap":"var-kept","varTrapOwn":true,"varReadonly":"var-own","varSameProto":true,"varOwnProto":true,"varInjectedUndef":true,"fileVal":"hello-file","fileOwn":true,"fileSameProto":true,"jsonTrap":"from-json","jsonTrapOwn":true,"jsonReadonly":"json-own","jsonSameProto":true,"jsonOwnProto":true,"jsonPUndef":true}`
	if res2.Result != want {
		t.Fatalf("got %#v, want %s", res2.Result, want)
	}
}

func TestStrictIntValidationJSOpts(t *testing.T) {
	vm := goja.New()
	val, err := vm.RunString(`({
		zero: 0,
		negZero: -0,
		neg: -5,
		pos: 12,
		intFloat: 4.0,
		frac: 1.5,
		nanVal: NaN,
		infVal: Infinity,
		negInfVal: -Infinity,
		hugeVal: 1e25,
		strNum: "3",
		strBad: "abc",
		boolTrue: true,
		boolFalse: false,
		obj: { a: 1 },
		arr: [1],
		boxedNum: new Number(5),
		nullVal: null,
		undefVal: undefined
	})`)
	if err != nil {
		t.Fatal(err)
	}
	o := jsOpts{val.ToObject(vm)}

	for k, want := range map[string]int{
		"zero":     0,
		"negZero":  0,
		"neg":      -5,
		"pos":      12,
		"intFloat": 4,
	} {
		if got, ok := o.optInt(k); !ok || got != want {
			t.Fatalf("optInt(%q) = (%d, %v), want (%d, true)", k, got, ok, want)
		}
		if got, ok := o.optIntStrict(vm, k, "test()"); !ok || got != want {
			t.Fatalf("optIntStrict(%q) = (%d, %v), want (%d, true)", k, got, ok, want)
		}
	}

	for _, k := range []string{"nullVal", "undefVal", "missing"} {
		if _, ok := o.optInt(k); ok {
			t.Fatalf("optInt(%q) should return ok=false", k)
		}
		if _, ok := o.optIntStrict(vm, k, "test()"); ok {
			t.Fatalf("optIntStrict(%q) should return ok=false", k)
		}
	}

	invalidKeys := []string{"frac", "nanVal", "infVal", "negInfVal", "hugeVal", "strNum", "strBad", "boolTrue", "boolFalse", "obj", "arr", "boxedNum"}
	for _, k := range invalidKeys {
		if got, ok := o.optInt(k); ok {
			t.Fatalf("optInt(%q) = (%d, true), want (0, false)", k, got)
		}
		for _, tc := range []struct {
			name string
			fn   func()
		}{
			{"optIntStrict", func() { _, _ = o.optIntStrict(vm, k, "test()") }},
			{"optPosInt", func() { _, _ = o.optPosInt(vm, k, "test()") }},
			{"optNonNegInt", func() { _, _ = o.optNonNegInt(vm, k, "test()") }},
		} {
			func() {
				defer func() {
					r := recover()
					if r == nil {
						t.Fatalf("%s(%q) did not panic with TypeError", tc.name, k)
					}
					msg := fmt.Sprint(r)
					if !strings.Contains(msg, "TypeError") || !strings.Contains(msg, k) {
						t.Fatalf("%s(%q) panic = %q, want TypeError mentioning %q", tc.name, k, msg, k)
					}
				}()
				tc.fn()
			}()
		}
	}
}

func TestStrictIntValidationFSReadRange(t *testing.T) {
	ws := t.TempDir()
	mustWriteFile(t, filepath.Join(ws, "notes.txt"), "line1\nline2\nline3")

	res := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code: `({
			readStartNullEnd: fs.read("notes.txt", 2, null),
			readNullStartNullEnd: fs.read("notes.txt", null, null),
			readNullStartEnd: fs.read("notes.txt", null, 2),
			readStartZeroEnd: fs.read("notes.txt", 1, 0),
			readLinesStartNullEnd: fs.readLines("notes.txt", 1, null),
			readLinesNullStartEnd: fs.readLines("notes.txt", null, 2),
			readLinesStart2NullEnd: fs.readLines("notes.txt", 2, null),
		})`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	got := res.Result.(map[string]any)
	want := map[string]string{
		"readStartNullEnd":       "line2\nline3",
		"readNullStartNullEnd":   "line1\nline2\nline3",
		"readNullStartEnd":       "line1\nline2",
		"readStartZeroEnd":       "",
		"readLinesStartNullEnd":  "1: line1\n2: line2\n3: line3",
		"readLinesNullStartEnd":  "1: line1\n2: line2",
		"readLinesStart2NullEnd": "2: line2\n3: line3",
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %q, want %q", k, got[k], w)
		}
	}

	invalidCalls := []string{
		`fs.read("notes.txt", 1, NaN)`,
		`fs.read("notes.txt", 1, Infinity)`,
		`fs.read("notes.txt", 1, -Infinity)`,
		`fs.read("notes.txt", 1, "2")`,
		`fs.read("notes.txt", 1, true)`,
		`fs.read("notes.txt", 1, {})`,
		`fs.read("notes.txt", 1, [2])`,
		`fs.read("notes.txt", 1, 2.5)`,
		`fs.read("notes.txt", NaN, 2)`,
		`fs.read("notes.txt", "1", 2)`,
		`fs.read("notes.txt", {}, 2)`,
		`fs.readLines("notes.txt", 1, NaN)`,
		`fs.readLines("notes.txt", 1, {})`,
		`fs.readLines("notes.txt", Infinity, null)`,
		`fs.readLines("notes.txt", "1", null)`,
	}
	for _, code := range invalidCalls {
		r := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: code})
		if r.Error == "" || !strings.Contains(r.Error, "TypeError") {
			t.Errorf("%s: got err=%q result=%v, want TypeError", code, r.Error, r.Result)
		}
	}
}

func TestStrictIntValidationZipRead(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "sample.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "notes.txt", data: []byte("line1\nline2\nline3")},
	})

	res := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code: `({
			posStartNullEnd: zip.read("sample.zip", "notes.txt", 2, null),
			posNullStartEnd: zip.read("sample.zip", "notes.txt", null, 2),
			posNullBoth: zip.read("sample.zip", "notes.txt", null, null),
			objEndZero: zip.read("sample.zip", "notes.txt", { startLine: 1, endLine: 0 }),
			objOnlyEndZero: zip.read("sample.zip", "notes.txt", { endLine: 0 }),
			objEndNeg: zip.read("sample.zip", "notes.txt", { startLine: 1, endLine: -1 }),
			objStartNullEnd: zip.read("sample.zip", "notes.txt", { startLine: 2, endLine: null }),
		})`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	got := res.Result.(map[string]any)
	want := map[string]string{
		"posStartNullEnd": "line2\nline3",
		"posNullStartEnd": "line1\nline2",
		"posNullBoth":     "line1\nline2\nline3",
		"objEndZero":      "",
		"objOnlyEndZero":  "",
		"objEndNeg":       "",
		"objStartNullEnd": "line2\nline3",
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %q, want %q", k, got[k], w)
		}
	}

	invalidCalls := []string{
		`zip.read("sample.zip", "notes.txt", "base64")`,
		`zip.read("sample.zip", "notes.txt", 1, NaN)`,
		`zip.read("sample.zip", "notes.txt", NaN)`,
		`zip.read("sample.zip", "notes.txt", Infinity)`,
		`zip.read("sample.zip", "notes.txt", true)`,
		`zip.read("sample.zip", "notes.txt", [1, 2])`,
		`zip.read("sample.zip", "notes.txt", /foo/)`,
		`zip.read("sample.zip", "notes.txt", 1.5)`,
		`zip.read("sample.zip", "notes.txt", 1, "2")`,
		`zip.read("sample.zip", "notes.txt", 1, {})`,
		`zip.read("sample.zip", "notes.txt", 1, Infinity)`,
		`zip.read("sample.zip", "notes.txt", { startLine: NaN })`,
		`zip.read("sample.zip", "notes.txt", { endLine: "2" })`,
		`zip.read("sample.zip", "notes.txt", { startLine: {} })`,
		`zip.read("sample.zip", "notes.txt", { endLine: Infinity })`,
		`zip.read("sample.zip", "notes.txt", { startLine: true })`,
	}
	for _, code := range invalidCalls {
		r := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: code})
		if r.Error == "" || !strings.Contains(r.Error, "TypeError") {
			t.Errorf("%s: got err=%q result=%v, want TypeError", code, r.Error, r.Result)
		}
	}
}

func TestStrictIntValidationShellJobs(t *testing.T) {
	ws := t.TempDir()
	allowShell := true

	// Invalid jobId and waitMs inputs must throw TypeError instead of coercing to 0 ("unknown job id 0").
	invalidCalls := []string{
		`sh.wait(null)`,
		`sh.wait(undefined)`,
		`sh.wait(0)`,
		`sh.wait(-1)`,
		`sh.wait(NaN)`,
		`sh.wait(Infinity)`,
		`sh.wait("1")`,
		`sh.wait({ jobId: 1 })`,
		`sh.wait(true)`,
		`sh.wait(1.5)`,
		`sh.wait(1, NaN)`,
		`sh.wait(1, Infinity)`,
		`sh.wait(1, -1)`,
		`sh.wait(1, "100")`,
		`sh.wait(1, {})`,
		`sh.wait(1, true)`,
		`sh.kill(null)`,
		`sh.kill(undefined)`,
		`sh.kill(0)`,
		`sh.kill(-1)`,
		`sh.kill(NaN)`,
		`sh.kill(Infinity)`,
		`sh.kill("1")`,
		`sh.kill({ jobId: 1 })`,
		`sh.kill(true)`,
		`sh.kill(1.5)`,
	}
	for _, code := range invalidCalls {
		r := runCodeExec(ExecRequest{Cwd: ws, AllowShell: &allowShell, Code: code})
		if r.Error == "" || !strings.Contains(r.Error, "TypeError") {
			t.Errorf("%s: got err=%q result=%v, want TypeError", code, r.Error, r.Result)
		}
		if strings.Contains(r.Error, "unknown job id") {
			t.Errorf("%s: unexpectedly reached job lookup: %q", code, r.Error)
		}
	}

	// Valid jobId with null, undefined, and 0 waitMs must work properly.
	res := runCodeExec(ExecRequest{
		Cwd:        ws,
		AllowShell: &allowShell,
		Code: `
			const j1 = sh.spawn("echo ok1");
			const r1 = sh.wait(j1.jobId, null);
			const j2 = sh.spawn("echo ok2");
			const r2 = sh.wait(j2.jobId, undefined);
			const j3 = sh.spawn("echo ok3");
			const r3 = sh.wait(j3.jobId, 0);
			const r3Done = sh.wait(j3.jobId, 5000);
			({ c1: r1.code, c2: r2.code, r3Valid: typeof r3.running === "boolean", c3: r3Done.code })
		`,
	})
	if res.Error != "" {
		t.Fatalf("valid sh.wait with null/undefined/0 waitMs failed: %s", res.Error)
	}
	got := res.Result.(map[string]any)
	if got["c1"] != int64(0) || got["c2"] != int64(0) || got["r3Valid"] != true || got["c3"] != int64(0) {
		t.Fatalf("unexpected sh.wait results: %+v", got)
	}
}

func TestStrictIntValidationShellCheckOpts(t *testing.T) {
	ws := t.TempDir()
	allowShell := true

	// Valid zero and null/undefined options.
	res := runCodeExec(ExecRequest{
		Cwd:        ws,
		AllowShell: &allowShell,
		Code: `({
			zeros: sh.check("echo ok", { tailLines: 0, contextLines: 0 }),
			nulls: sh.check("echo ok", { tailLines: null, contextLines: undefined }),
		})`,
	})
	if res.Error != "" {
		t.Fatalf("valid sh.check opts failed: %s", res.Error)
	}

	// Invalid non-numeric / non-finite options must throw TypeError naming the option key.
	cases := []struct {
		code string
		key  string
	}{
		{`sh.check("echo ok", { tailLines: NaN })`, "tailLines"},
		{`sh.check("echo ok", { tailLines: Infinity })`, "tailLines"},
		{`sh.check("echo ok", { tailLines: "3" })`, "tailLines"},
		{`sh.check("echo ok", { tailLines: {} })`, "tailLines"},
		{`sh.check("echo ok", { tailLines: true })`, "tailLines"},
		{`sh.check("echo ok", { tailLines: 1.5 })`, "tailLines"},
		{`sh.check("echo ok", { contextLines: "abc" })`, "contextLines"},
		{`sh.check("echo ok", { contextLines: NaN })`, "contextLines"},
		{`sh.check("echo ok", { contextLines: Infinity })`, "contextLines"},
		{`sh.check("echo ok", { contextLines: {} })`, "contextLines"},
	}
	for _, tc := range cases {
		r := runCodeExec(ExecRequest{Cwd: ws, AllowShell: &allowShell, Code: tc.code})
		if r.Error == "" || !strings.Contains(r.Error, "TypeError") || !strings.Contains(r.Error, tc.key) {
			t.Errorf("%s: got err=%q, want TypeError mentioning %q", tc.code, r.Error, tc.key)
		}
	}
}

func TestParseShellOptsAliasesAndPrecedence(t *testing.T) {
	vm := goja.New()
	assertTypeError := func(name, wantSub string, fn func()) {
		t.Helper()
		defer func() {
			r := recover()
			if r == nil {
				t.Fatalf("%s: expected TypeError panic, got nil", name)
			}
			msg := fmt.Sprint(r)
			if !strings.Contains(msg, "TypeError") || (wantSub != "" && !strings.Contains(msg, wantSub)) {
				t.Fatalf("%s: got panic %q, want TypeError containing %q", name, msg, wantSub)
			}
		}()
		fn()
	}

	// parseShellRunOpts: aliases work.
	runAliasVal, err := vm.RunString(`({ headLines: 2, tailLines: 3, filter: /ERR/, timeout: 2500 })`)
	if err != nil {
		t.Fatal(err)
	}
	runAlias := parseShellRunOpts(vm, runAliasVal, "sh.run", true, true)
	if runAlias.head != 2 || runAlias.tail != 3 || runAlias.timeoutMs != 2500 || runAlias.grepRe == nil || !runAlias.grepRe.MatchString("ERR") {
		t.Fatalf("parseShellRunOpts aliases: got %+v", runAlias)
	}
	runParAlias := parseShellRunOpts(vm, runAliasVal, "sh.parallel", false, true)
	if runParAlias.timeoutMs != 2500 {
		t.Fatalf("parseShellRunOpts(allowDetach=false) timeout alias: got %+v", runParAlias)
	}

	// parseShellRunOpts: canonical keys take precedence over aliases (including timeoutMs: 0).
	runPrecVal, err := vm.RunString(`({ head: 1, headLines: 9, tail: 2, tailLines: 8, grep: /CANON/, filter: /ALIAS/, timeoutMs: 0, timeout: 5000 })`)
	if err != nil {
		t.Fatal(err)
	}
	runPrec := parseShellRunOpts(vm, runPrecVal, "sh.run", true, true)
	if runPrec.head != 1 || runPrec.tail != 2 || runPrec.timeoutMs != 0 || runPrec.grepRe == nil || !runPrec.grepRe.MatchString("CANON") || runPrec.grepRe.MatchString("ALIAS") {
		t.Fatalf("parseShellRunOpts canonical precedence: got %+v", runPrec)
	}
	runPrecPosVal, err := vm.RunString(`({ timeoutMs: 150, timeout: 5000 })`)
	if err != nil {
		t.Fatal(err)
	}
	if got := parseShellRunOpts(vm, runPrecPosVal, "sh.parallel", false, true); got.timeoutMs != 150 {
		t.Fatalf("parseShellRunOpts(allowDetach=false) canonical timeoutMs precedence: got %d, want 150", got.timeoutMs)
	}

	// parseShellRunOpts: invalid timeout values throw TypeError standalone and alongside valid timeoutMs.
	for _, tc := range []struct {
		name string
		expr string
	}{
		{"negative", `({ timeout: -1 })`},
		{"float", `({ timeout: 1.5 })`},
		{"string", `({ timeout: "5000" })`},
		{"alongside_valid_timeoutMs", `({ timeoutMs: 5000, timeout: -1 })`},
		{"alongside_valid_timeoutMs_nonint", `({ timeoutMs: 5000, timeout: "5000" })`},
	} {
		badVal, err := vm.RunString(tc.expr)
		if err != nil {
			t.Fatal(err)
		}
		assertTypeError("parseShellRunOpts("+tc.name+")", "timeout", func() {
			_ = parseShellRunOpts(vm, badVal, "sh.run", true, true)
		})
		assertTypeError("parseShellRunOpts(allowDetach=false, "+tc.name+")", "timeout", func() {
			_ = parseShellRunOpts(vm, badVal, "sh.parallel", false, true)
		})
	}

	// parseShellRunOpts: detachAfterMs remains restricted to allowDetach=true.
	detachVal, err := vm.RunString(`({ detachAfterMs: 100 })`)
	if err != nil {
		t.Fatal(err)
	}
	if got := parseShellRunOpts(vm, detachVal, "sh.run", true, true); got.detachAfterMs != 100 {
		t.Fatalf("parseShellRunOpts allowDetach=true: got detachAfterMs=%d, want 100", got.detachAfterMs)
	}
	assertTypeError("sh.parallel detachAfterMs", "unknown option", func() {
		_ = parseShellRunOpts(vm, detachVal, "sh.parallel", false, true)
	})

	// parseShellCheckOpts: aliases work including zero for tail/context and timeout alias.
	chkAliasVal, err := vm.RunString(`({ tail: 0, context: 0, grep: /FAIL/, maxHits: 7, timeout: 3500 })`)
	if err != nil {
		t.Fatal(err)
	}
	chkAlias := parseShellCheckOpts(vm, chkAliasVal, "sh.check", true)
	if chkAlias.tailLines != 0 || chkAlias.contextLines != 0 || chkAlias.maxMatches != 7 || chkAlias.timeoutMs != 3500 || chkAlias.filterRe == nil || !chkAlias.filterRe.MatchString("FAIL") {
		t.Fatalf("parseShellCheckOpts aliases: got %+v", chkAlias)
	}
	chkAllAlias := parseShellCheckOpts(vm, chkAliasVal, "sh.checkAll", false)
	if chkAllAlias.timeoutMs != 3500 {
		t.Fatalf("parseShellCheckOpts(allowDetach=false) timeout alias: got %+v", chkAllAlias)
	}

	// parseShellCheckOpts: all limit aliases work.
	for _, key := range []string{"maxHits", "maxResults", "limit", "max"} {
		v, err := vm.RunString(fmt.Sprintf(`({ %s: 4 })`, key))
		if err != nil {
			t.Fatal(err)
		}
		got := parseShellCheckOpts(vm, v, "sh.check", true)
		if got.maxMatches != 4 {
			t.Fatalf("parseShellCheckOpts(%s: 4): got maxMatches=%d, want 4", key, got.maxMatches)
		}
	}

	// parseShellCheckOpts: canonical keys take precedence (including 0 for tailLines/contextLines/timeoutMs).
	chkPrecVal, err := vm.RunString(`({ tailLines: 0, tail: 5, contextLines: 0, context: 4, filter: /CANON/, grep: /ALIAS/, maxMatches: 3, maxHits: 9, maxResults: 10, limit: 11, max: 12, timeoutMs: 0, timeout: 5000 })`)
	if err != nil {
		t.Fatal(err)
	}
	chkPrec := parseShellCheckOpts(vm, chkPrecVal, "sh.check", true)
	if chkPrec.tailLines != 0 || chkPrec.contextLines != 0 || chkPrec.maxMatches != 3 || chkPrec.timeoutMs != 0 || chkPrec.filterRe == nil || !chkPrec.filterRe.MatchString("CANON") || chkPrec.filterRe.MatchString("ALIAS") {
		t.Fatalf("parseShellCheckOpts canonical precedence: got %+v", chkPrec)
	}
	if got := parseShellCheckOpts(vm, runPrecPosVal, "sh.checkAll", false); got.timeoutMs != 150 {
		t.Fatalf("parseShellCheckOpts(allowDetach=false) canonical timeoutMs precedence: got %d, want 150", got.timeoutMs)
	}

	// parseShellCheckOpts: negative/non-integer values for tail/context/timeout throw TypeError; detachAfterMs rejected when allowDetach=false.
	for _, key := range []string{"tail", "context", "timeout"} {
		badVal, err := vm.RunString(fmt.Sprintf(`({ %s: -1 })`, key))
		if err != nil {
			t.Fatal(err)
		}
		assertTypeError("parseShellCheckOpts("+key+": -1)", key, func() {
			_ = parseShellCheckOpts(vm, badVal, "sh.check", true)
		})
	}
	for _, tc := range []struct {
		name string
		expr string
	}{
		{"float", `({ timeout: 1.5 })`},
		{"string", `({ timeout: "5000" })`},
		{"alongside_valid_timeoutMs", `({ timeoutMs: 5000, timeout: -1 })`},
		{"alongside_valid_timeoutMs_nonint", `({ timeoutMs: 5000, timeout: "5000" })`},
	} {
		badVal, err := vm.RunString(tc.expr)
		if err != nil {
			t.Fatal(err)
		}
		assertTypeError("parseShellCheckOpts("+tc.name+")", "timeout", func() {
			_ = parseShellCheckOpts(vm, badVal, "sh.check", true)
		})
		assertTypeError("parseShellCheckOpts(allowDetach=false, "+tc.name+")", "timeout", func() {
			_ = parseShellCheckOpts(vm, badVal, "sh.checkAll", false)
		})
	}
	assertTypeError("sh.checkAll detachAfterMs", "unknown option", func() {
		_ = parseShellCheckOpts(vm, detachVal, "sh.checkAll", false)
	})
}

func TestHarmonizedSiblingOptionAliasesEndToEnd(t *testing.T) {
	ws := t.TempDir()
	mustWriteFile(t, filepath.Join(ws, "sample.go"), `package sample

func TargetSym() int { return 1 }
func TargetSymAlt() int { return 2 }

func CallOne() int { return TargetSym() }
func CallTwo() int { return TargetSym() }
func CallThree() int { return TargetSym() }
`)
	mustWriteFile(t, filepath.Join(ws, "hits.txt"), "needle 1\nneedle 2\nneedle 3\nneedle 4\n")
	createTestZip(t, filepath.Join(ws, "archive.zip"), map[string]string{
		"a.txt": "needle a1\nneedle a2\nneedle a3\n",
		"b.txt": "needle b1\nneedle b2\n",
		"c.txt": "other\n",
	})

	// Search and archive helpers accept harmonized maxResults / maxMatches aliases.
	readRes := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code: `({
			grep: fs.grep("needle", "hits.txt", { maxResults: 2 }).length,
			grepManyTop: fs.grepMany(["needle"], "hits.txt", { maxResults: 2 })[0].hits.length,
			grepManyItem: fs.grepMany([{ pattern: "needle", maxResults: 1 }], "hits.txt")[0].hits.length,
			findSym: fs.findSymbol("TargetSym", "*.go", { maxMatches: 1 }).length,
			callers: fs.callers("TargetSym", "*.go", { maxMatches: 2 }).length,
			zipList: zip.list("archive.zip", { maxResults: 2 }).length,
			zipGrep: zip.grep("archive.zip", "needle", { maxResults: 2 }).length,
		})`,
	})
	if readRes.Error != "" {
		t.Fatalf("harmonized search/zip option aliases failed: %s", readRes.Error)
	}
	gotRead := readRes.Result.(map[string]any)
	wantRead := map[string]int64{
		"grep":         2,
		"grepManyTop":  2,
		"grepManyItem": 1,
		"findSym":      1,
		"callers":      2,
		"zipList":      2,
		"zipGrep":      2,
	}
	for k, want := range wantRead {
		if gotRead[k] != want {
			t.Errorf("%s = %v, want %d", k, gotRead[k], want)
		}
	}

	// Shell helpers accept harmonized aliases across sh.run, sh.parallel, sh.check, and sh.checkAll.
	allowShell := true
	execRes := runCodeExec(ExecRequest{
		Cwd:        ws,
		AllowShell: &allowShell,
		Code: `
			const runHead = sh.run("printf 'l1\\nl2\\nl3\\nl4\\n'", { headLines: 1 });
			const runTail = sh.run("printf 'l1\\nl2\\nl3\\nl4\\n'", { tailLines: 1 });
			const runFilter = sh.run("printf 'ok\\nMATCH_A\\nMATCH_B\\n'", { filter: /MATCH_/, tailLines: 1 });
			const par = sh.parallel(["printf 'a1\\na2\\na3\\n'"], { tailLines: 1, filter: /a/ });
			const chk1 = sh.check("printf 'ok\\nERR 1\\nERR 2\\nERR 3\\n'; exit 1", { grep: /ERR/, maxHits: 1, tail: 1, context: 0 });
			const chk2 = sh.check("printf 'ok\\nERR 1\\nERR 2\\n'; exit 1", { grep: /ERR/, maxResults: 1, tail: 0, context: 0 });
			const chk3 = sh.check("printf 'ok\\nERR 1\\nERR 2\\n'; exit 1", { grep: /ERR/, limit: 1, tail: 0, context: 0 });
			const chk4 = sh.check("printf 'ok\\nERR 1\\nERR 2\\n'; exit 1", { grep: /ERR/, max: 1, tail: 0, context: 0 });
			const chkAll = sh.checkAll(["printf 'ok\\nERR 1\\nERR 2\\n'; exit 1"], { grep: /ERR/, maxResults: 1, tail: 1, context: 0 });
			({
				runHead: runHead.stdout,
				runTail: runTail.stdout,
				runFilter: runFilter.stdout,
				parTail: par[0].stdout,
				chk1Matches: chk1.matches.length,
				chk1Tail: chk1.tail.length,
				chk2Matches: chk2.matches.length,
				chk2Tail: chk2.tail ? chk2.tail.length : 0,
				chk3Matches: chk3.matches.length,
				chk4Matches: chk4.matches.length,
				chkAllMatches: chkAll.results[0].matches.length,
				chkAllTail: chkAll.results[0].tail.length,
			})
		`,
	})
	if execRes.Error != "" {
		t.Fatalf("harmonized shell option aliases failed: %s", execRes.Error)
	}
	gotExec := execRes.Result.(map[string]any)
	if !strings.Contains(fmt.Sprint(gotExec["runHead"]), "l1") || strings.Contains(fmt.Sprint(gotExec["runHead"]), "l2") {
		t.Errorf("sh.run headLines failed: %q", gotExec["runHead"])
	}
	if !strings.Contains(fmt.Sprint(gotExec["runTail"]), "l4") || strings.Contains(fmt.Sprint(gotExec["runTail"]), "l1") {
		t.Errorf("sh.run tailLines failed: %q", gotExec["runTail"])
	}
	if !strings.Contains(fmt.Sprint(gotExec["runFilter"]), "MATCH_B") || strings.Contains(fmt.Sprint(gotExec["runFilter"]), "ok") {
		t.Errorf("sh.run filter+tailLines failed: %q", gotExec["runFilter"])
	}
	if !strings.Contains(fmt.Sprint(gotExec["parTail"]), "a3") || strings.Contains(fmt.Sprint(gotExec["parTail"]), "a1") {
		t.Errorf("sh.parallel tailLines+filter failed: %q", gotExec["parTail"])
	}
	for _, k := range []string{"chk1Matches", "chk1Tail", "chk2Matches", "chk3Matches", "chk4Matches", "chkAllMatches", "chkAllTail"} {
		if gotExec[k] != int64(1) {
			t.Errorf("%s = %v, want 1", k, gotExec[k])
		}
	}
	if gotExec["chk2Tail"] != int64(0) {
		t.Errorf("chk2Tail = %v, want 0", gotExec["chk2Tail"])
	}

	// Unknown option keys must still throw TypeError listing valid keys.
	badCases := []struct {
		readOnly bool
		code     string
	}{
		{true, `fs.grep("needle", "hits.txt", { bogusOpt: 1 })`},
		{true, `fs.grepMany(["needle"], "hits.txt", { bogusOpt: 1 })`},
		{true, `fs.grepMany([{ pattern: "needle", bogusOpt: 1 }], "hits.txt")`},
		{true, `fs.findSymbol("TargetSym", "*.go", { bogusOpt: 1 })`},
		{true, `fs.callers("TargetSym", "*.go", { bogusOpt: 1 })`},
		{true, `zip.list("archive.zip", { bogusOpt: 1 })`},
		{true, `zip.grep("archive.zip", "needle", { bogusOpt: 1 })`},
		{false, `sh.run("echo ok", { bogusOpt: 1 })`},
		{false, `sh.parallel(["echo ok"], { bogusOpt: 1 })`},
		{false, `sh.check("echo ok", { bogusOpt: 1 })`},
		{false, `sh.checkAll(["echo ok"], { bogusOpt: 1 })`},
	}
	for _, tc := range badCases {
		var r ExecResult
		if tc.readOnly {
			r = runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: tc.code})
		} else {
			r = runCodeExec(ExecRequest{Cwd: ws, AllowShell: &allowShell, Code: tc.code})
		}
		if r.Error == "" || !strings.Contains(r.Error, "TypeError") || !strings.Contains(r.Error, "unknown option") || !strings.Contains(r.Error, "valid:") {
			t.Errorf("%s: got err=%q, want TypeError unknown option listing valid keys", tc.code, r.Error)
		}
	}
}

func TestTypedDynamicArray_ObjectIdentityInPlaceAndNestedMutations(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("package main\nfunc Foo() { Bar() }\nfunc Bar() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Object identity (arr[0] === arr[0]), Map keys, in-place property mutation, and export propagation.
	r1 := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code: `
			const hits = fs.grep("Foo");
			const sameRef = hits[0] === hits[0];
			const m = new Map();
			m.set(hits[0], "seen");
			const mapHit = m.get(hits[0]) === "seen";
			hits.forEach(h => { h.tag = "reviewed"; h.extraB = 2; h.extraA = 1; });
			const keys = Object.keys(hits[0]);
			return { sameRef, mapHit, readBack: hits[0].tag, keys, hits };
		`,
	})
	if r1.Error != "" {
		t.Fatalf("r1 failed: %s", r1.Error)
	}
	m1 := r1.Result.(map[string]any)
	if m1["sameRef"] != true || m1["mapHit"] != true || m1["readBack"] != "reviewed" {
		t.Fatalf("identity/in-place mutation failed: %#v", m1)
	}
	// Deterministic ES262 insertion order for extra keys.
	keysBytes, _ := json.Marshal(m1["keys"])
	if string(keysBytes) != `["file","line","text","tag","extraB","extraA"]` {
		t.Fatalf("unexpected deterministic key order: %s", string(keysBytes))
	}
	hitsExport := m1["hits"].([]any)
	h0 := hitsExport[0].(map[string]any)
	if h0["tag"] != "reviewed" {
		t.Fatalf("expected in-place mutated tag in exported hits, got %#v", h0)
	}

	// 2. Nested slice identity & mutation on fs.grepMany (hits) and fs.callers (hitLines/snippets).
	r2 := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code: `
			const gm = fs.grepMany(["Foo"]);
			const sameNested = gm[0].hits === gm[0].hits;
			gm[0].hits[0].note = "annotated";
			gm[0].hits.push({ file: "added.go", line: 99, text: "added" });
			const callers = fs.callers("Bar");
			const sameLines = callers[0].hitLines === callers[0].hitLines;
			callers[0].hitLines.push(777);
			return { sameNested, sameLines, gmLen: gm[0].hits.length, gm, callers };
		`,
	})
	if r2.Error != "" {
		t.Fatalf("r2 failed: %s", r2.Error)
	}
	m2 := r2.Result.(map[string]any)
	if m2["sameNested"] != true || m2["sameLines"] != true {
		t.Fatalf("nested slice identity failed: %#v", m2)
	}
	gmJSON, _ := json.Marshal(m2["gm"])
	if !strings.Contains(string(gmJSON), `"note":"annotated"`) || !strings.Contains(string(gmJSON), `"added.go"`) {
		t.Fatalf("expected nested hits mutations in exported grepMany, got: %s", string(gmJSON))
	}
	callersJSON, _ := json.Marshal(m2["callers"])
	if !strings.Contains(string(callersJSON), "777") {
		t.Fatalf("expected pushed hitLine 777 in exported callers, got: %s", string(callersJSON))
	}

	// 3. COW materialize preserves previously accessed element identity & mutations + handles cycles safely.
	r3 := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code: `
			const hits = fs.grep("Foo");
			const first = hits[0];
			first.tag = "before-push";
			hits.push({ file: "z.go", line: 1, text: "z" });
			const stillSame = hits[0] === first && hits[0].tag === "before-push";
			first.self = hits;
			return { stillSame, hits };
		`,
	})
	if r3.Error != "" {
		t.Fatalf("r3 failed: %s", r3.Error)
	}
	m3 := r3.Result.(map[string]any)
	if m3["stillSame"] != true {
		t.Fatalf("COW materialize did not preserve cached element identity: %#v", m3)
	}
	cJSON, _ := json.Marshal(m3["hits"])
	if !strings.Contains(string(cJSON), `"[Circular]"`) {
		t.Fatalf("expected cycle marker in exported hits, got: %s", string(cJSON))
	}

	// 4. Read-only iteration still returns O(1) unwrapped typed Go slice.
	r4 := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code:     `const hits = fs.grep("Foo"); let n = 0; for (const h of hits) { if (h.line > 0) n++; } return hits;`,
	})
	if r4.Error != "" {
		t.Fatalf("r4 failed: %s", r4.Error)
	}
	if _, ok := r4.Result.([]grepHit); !ok {
		t.Fatalf("expected read-only iterated array to unwrap as []grepHit, got %T", r4.Result)
	}
}

func TestShellTimeoutMsOption(t *testing.T) {
	ws := t.TempDir()
	allowShell := true

	tests := []struct {
		name string
		code string
	}{
		{name: "sh.run succeeds within timeoutMs", code: `var r = sh.run("echo ok", { timeoutMs: 5000 }); return { ok: r.ok, timedOut: r.timedOut };`},
		{name: "sh.check succeeds within timeoutMs", code: `var r = sh.check("echo ok", { timeoutMs: 5000 }); return { ok: r.ok, timedOut: r.timedOut };`},
		{name: "sh.parallel accepts timeoutMs", code: `var r = sh.parallel(["echo a", "echo b"], { timeoutMs: 5000 }); return { ok: r[0].ok && r[1].ok };`},
		{name: "sh.checkAll accepts timeoutMs", code: `var r = sh.checkAll(["echo a", "echo b"], { timeoutMs: 5000 }); return { ok: r.ok };`},
		{name: "sh.run succeeds within timeout alias", code: `var r = sh.run("echo ok", { timeout: 5000 }); return { ok: r.ok, timedOut: r.timedOut };`},
		{name: "sh.check succeeds within timeout alias", code: `var r = sh.check("echo ok", { timeout: 5000 }); return { ok: r.ok, timedOut: r.timedOut };`},
		{name: "sh.parallel accepts timeout alias", code: `var r = sh.parallel(["echo a", "echo b"], { timeout: 5000 }); return { ok: r[0].ok && r[1].ok };`},
		{name: "sh.checkAll accepts timeout alias", code: `var r = sh.checkAll(["echo a", "echo b"], { timeout: 5000 }); return { ok: r.ok };`},
		{name: "canonical timeoutMs 0 overrides small timeout alias", code: `var r = sh.run("sleep 0.15 && echo ok", { timeoutMs: 0, timeout: 10 }); return { ok: r.ok, timedOut: r.timedOut };`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{Cwd: ws, AllowShell: &allowShell, Code: tc.code})
			if res.Error != "" {
				t.Fatalf("unexpected error: %s", res.Error)
			}
			got := fmt.Sprint(res.Result)
			if !strings.Contains(got, "ok:true") && !strings.Contains(got, "ok: true") {
				t.Fatalf("expected ok=true, got %s", res.Result)
			}
		})
	}

	timeoutCases := []struct {
		name string
		code string
	}{
		{name: "sh.check times out at timeoutMs", code: `var r = sh.check("sleep 5", { timeoutMs: 120 }); return { ok: r.ok, timedOut: r.timedOut };`},
		{name: "sh.run times out at timeout alias", code: `var r = sh.run("sleep 5", { timeout: 120 }); return { ok: r.ok, timedOut: r.timedOut };`},
		{name: "sh.check times out at timeout alias", code: `var r = sh.check("sleep 5", { timeout: 120 }); return { ok: r.ok, timedOut: r.timedOut };`},
		{name: "canonical timeoutMs takes precedence over timeout alias", code: `var r = sh.run("sleep 5", { timeoutMs: 120, timeout: 5000 }); return { ok: r.ok, timedOut: r.timedOut };`},
	}
	for _, tc := range timeoutCases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{Cwd: ws, AllowShell: &allowShell, TimeoutMs: 10000, Code: tc.code})
			if res.Error != "" {
				t.Fatalf("unexpected error: %s", res.Error)
			}
			got := fmt.Sprint(res.Result)
			if !strings.Contains(got, "timedOut:true") && !strings.Contains(got, "timedOut: true") {
				t.Fatalf("expected timedOut=true, got %s", res.Result)
			}
		})
	}

	t.Run("negative and non-integer timeoutMs and timeout rejected", func(t *testing.T) {
		badCases := []struct {
			code string
			key  string
		}{
			{`sh.run("echo ok", { timeoutMs: -1 })`, "timeoutMs"},
			{`sh.check("echo ok", { timeoutMs: -1 })`, "timeoutMs"},
			{`sh.run("echo ok", { timeout: -1 })`, "timeout"},
			{`sh.check("echo ok", { timeout: -1 })`, "timeout"},
			{`sh.parallel(["echo ok"], { timeout: -1 })`, "timeout"},
			{`sh.checkAll(["echo ok"], { timeout: -1 })`, "timeout"},
			{`sh.run("echo ok", { timeout: 1.5 })`, "timeout"},
			{`sh.check("echo ok", { timeout: "5000" })`, "timeout"},
			{`sh.run("echo ok", { timeoutMs: 5000, timeout: -1 })`, "timeout"},
			{`sh.check("echo ok", { timeoutMs: 5000, timeout: "5000" })`, "timeout"},
		}
		for _, tc := range badCases {
			res := runCodeExec(ExecRequest{Cwd: ws, AllowShell: &allowShell, Code: tc.code})
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.key) {
				t.Fatalf("%s: expected TypeError mentioning %s, got %q", tc.code, tc.key, res.Error)
			}
		}
	})
}
