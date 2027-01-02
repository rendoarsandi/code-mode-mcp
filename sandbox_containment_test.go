package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"code-mode-mcp/internal/safepath"
	"github.com/dop251/goja"
)

func TestRunCodeExecWorkspaceContainment(t *testing.T) {
	setConfiguredRoot("")
	t.Cleanup(func() {
		setConfiguredRoot("")
	})

	parent := t.TempDir()
	allowed := filepath.Join(parent, "allowed")
	sub := filepath.Join(allowed, "sub")
	outside := filepath.Join(parent, "outside")
	for _, d := range []string{allowed, sub, outside} {
		mustMkdirAll(t, d)
	}
	mustWriteFile(t, filepath.Join(allowed, "f.txt"), "root")
	mustWriteFile(t, filepath.Join(sub, "f.txt"), "sub")
	mustWriteFile(t, filepath.Join(outside, "f.txt"), "outside")
	symlinkOutside := filepath.Join(allowed, "link-out")
	mustSymlink(t, outside, symlinkOutside)
	symlinkInside := filepath.Join(allowed, "link-sub")
	mustSymlink(t, sub, symlinkInside)

	traversal := filepath.Join(allowed, "..", "outside")

	// Verify both explicit ConfiguredRoot (-cwd) and CODE_MODE_CWD env var enforce containment.
	for _, mode := range []string{"configured_root", "env_code_mode_cwd"} {
		t.Run(mode, func(t *testing.T) {
			var cfgRoot string
			if mode == "configured_root" {
				cfgRoot = allowed
				t.Setenv("CODE_MODE_CWD", "")
			} else {
				t.Setenv("CODE_MODE_CWD", allowed)
			}

			// Allowed: root itself, subdirectory, and symlink pointing inside root
			for _, tc := range []struct {
				name string
				cwd  string
				want string
			}{
				{"default_root", "", "root"},
				{"explicit_root", allowed, "root"},
				{"subdirectory", sub, "sub"},
				{"symlink_inside", symlinkInside, "sub"},
			} {
				res := runCodeExec(ExecRequest{
					ConfiguredRoot: cfgRoot,
					Cwd:            tc.cwd,
					ReadOnly:       true,
					Code:           `fs.read("f.txt")`,
				})
				if res.Error != "" || res.Result != tc.want {
					t.Fatalf("%s: want %q without error, got err=%q res=%v", tc.name, tc.want, res.Error, res.Result)
				}
			}

			// Rejected: external directory, ../ traversal, symlink pointing outside
			for _, tc := range []struct {
				name string
				cwd  string
			}{
				{"external_dir", outside},
				{"dotdot_traversal", traversal},
				{"symlink_outside", symlinkOutside},
			} {
				for _, ro := range []bool{true, false} {
					res := runCodeExec(ExecRequest{
						ConfiguredRoot: cfgRoot,
						Cwd:            tc.cwd,
						ReadOnly:       ro,
						Code:           `fs.read("f.txt")`,
					})
					if res.Error == "" || !strings.Contains(res.Error, "escapes configured workspace root") {
						t.Fatalf("%s (readOnly=%v): expected containment error, got err=%q res=%v", tc.name, ro, res.Error, res.Result)
					}
					if res.resolvedCwd != "" {
						t.Fatalf("%s (readOnly=%v): expected empty resolvedCwd on rejection, got %q", tc.name, ro, res.resolvedCwd)
					}
				}
			}
		})
	}
}

func TestRunCodeExecSessionCwdContainment(t *testing.T) {
	setConfiguredRoot("")
	t.Cleanup(func() {
		setConfiguredRoot("")
	})

	parent := t.TempDir()
	allowed := filepath.Join(parent, "allowed")
	sub := filepath.Join(allowed, "sub")
	outside := filepath.Join(parent, "outside")
	for _, d := range []string{allowed, sub, outside} {
		mustMkdirAll(t, d)
	}
	mustWriteFile(t, filepath.Join(sub, "f.txt"), "sub")
	mustWriteFile(t, filepath.Join(outside, "f.txt"), "outside")

	sid := "sess-containment-test"

	// 1. Establish valid session cwd inside allowed root
	r1 := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		Cwd:            sub,
		ReadOnly:       true,
		SessionId:      sid,
		ResetSession:   true,
		Code:           `fs.read("f.txt")`,
	})
	if r1.Error != "" || r1.Result != "sub" {
		t.Fatalf("r1 failed: err=%q res=%v", r1.Error, r1.Result)
	}

	// 2. Attempt to switch session cwd outside root -> must fail and NOT mutate sess.cwd
	r2 := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		Cwd:            outside,
		ReadOnly:       true,
		SessionId:      sid,
		Code:           `fs.read("f.txt")`,
	})
	if r2.Error == "" || !strings.Contains(r2.Error, "escapes configured workspace root") {
		t.Fatalf("r2 expected containment error, got err=%q res=%v", r2.Error, r2.Result)
	}

	// 3. Subsequent call omitting cwd still uses previously valid sub directory
	r3 := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      sid,
		Code:           `fs.read("f.txt")`,
	})
	if r3.Error != "" || r3.Result != "sub" {
		t.Fatalf("r3 expected session cwd to remain sub, got err=%q res=%v", r3.Error, r3.Result)
	}

	// 4. If a session already cached an out-of-root cwd before containment was active, it is rejected
	sess := globalSessionPool.acquire(sid, true, false)
	sess.mu.Lock()
	sess.cwd = outside
	sess.mu.Unlock()

	r4 := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      sid,
		Code:           `fs.read("f.txt")`,
	})
	if r4.Error == "" || !strings.Contains(r4.Error, "escapes configured workspace root") {
		t.Fatalf("r4 expected cached outside sess.cwd to be rejected, got err=%q res=%v", r4.Error, r4.Result)
	}
}

func TestRunCodeExecUnconfinedBackwardCompat(t *testing.T) {
	setConfiguredRoot("")
	t.Setenv("CODE_MODE_CWD", "")

	dir1 := t.TempDir()
	dir2 := t.TempDir()
	mustWriteFile(t, filepath.Join(dir1, "f.txt"), "one")
	mustWriteFile(t, filepath.Join(dir2, "f.txt"), "two")

	r1 := runCodeExec(ExecRequest{Cwd: dir1, ReadOnly: true, Code: `fs.read("f.txt")`})
	if r1.Error != "" || r1.Result != "one" {
		t.Fatalf("r1 failed: err=%q res=%v", r1.Error, r1.Result)
	}
	r2 := runCodeExec(ExecRequest{Cwd: dir2, ReadOnly: false, Code: `fs.read("f.txt")`})
	if r2.Error != "" || r2.Result != "two" {
		t.Fatalf("r2 failed: err=%q res=%v", r2.Error, r2.Result)
	}
}

func TestRunCodeExecGitCeilingContainment(t *testing.T) {
	setConfiguredRoot("")
	t.Cleanup(func() {
		setConfiguredRoot("")
	})

	parentRepo := t.TempDir()
	runGitHelper(t, parentRepo, "init")
	const secretMarker = "SECRET_OUTSIDE_MARKER_12345"
	mustWriteFile(t, filepath.Join(parentRepo, "outside-marker.txt"), secretMarker+"\n")
	runGitHelper(t, parentRepo, "add", "outside-marker.txt")
	runGitHelper(t, parentRepo, "commit", "-m", "Add outside marker")

	allowed := filepath.Join(parentRepo, "allowed-workspace")
	nested := filepath.Join(allowed, "nested")
	mustMkdirAll(t, nested)
	mustWriteFile(t, filepath.Join(allowed, "inside.txt"), "inside\n")

	linkParent := t.TempDir()
	allowedLink := filepath.Join(linkParent, "workspace-link")
	mustSymlink(t, allowed, allowedLink)

	// Inherited GIT_CEILING_DIRECTORIES must be stripped so it cannot weaken containment.
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(parentRepo))

	modes := []struct {
		name           string
		configuredRoot string
		envCwd         string
	}{
		{name: "configured_root", configuredRoot: allowed, envCwd: ""},
		{name: "env_code_mode_cwd", configuredRoot: "", envCwd: allowed},
		{name: "symlink_configured_root", configuredRoot: allowedLink, envCwd: ""},
	}

	gitCalls := []struct {
		name string
		code string
	}{
		{name: "git.show", code: `git.show("HEAD:outside-marker.txt")`},
		{name: "git.status", code: `git.status()`},
		{name: "git.diff", code: `git.diff()`},
		{name: "git.log", code: `git.log()`},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv("CODE_MODE_CWD", mode.envCwd)
			for _, cwd := range []string{"", nested} {
				for _, ro := range []bool{true, false} {
					for _, gc := range gitCalls {
						res := runCodeExec(ExecRequest{
							ConfiguredRoot: mode.configuredRoot,
							Cwd:            cwd,
							ReadOnly:       ro,
							Code:           gc.code,
						})
						if res.Error == "" || !strings.Contains(strings.ToLower(res.Error), "not a git repository") {
							t.Fatalf("%s (cwd=%q readOnly=%v): expected 'not a git repository' error, got err=%q stdout=%q res=%v",
								gc.name, cwd, ro, res.Error, res.Stdout, res.Result)
						}
						if strings.Contains(res.Error, secretMarker) || strings.Contains(res.Stdout, secretMarker) {
							t.Fatalf("%s (cwd=%q readOnly=%v): leaked parent repo secret marker", gc.name, cwd, ro)
						}
					}
				}
			}
		})
	}

	// Unconfined mode (no ConfiguredRoot / CODE_MODE_CWD) still bounds git discovery to s.root.
	t.Run("unconfined_bounds_to_cwd", func(t *testing.T) {
		t.Setenv("CODE_MODE_CWD", "")
		res := runCodeExec(ExecRequest{
			Cwd:      allowed,
			ReadOnly: true,
			Code:     `git.show("HEAD:outside-marker.txt")`,
		})
		if res.Error == "" || !strings.Contains(strings.ToLower(res.Error), "not a git repository") {
			t.Fatalf("expected 'not a git repository' error in unconfined subdir, got err=%q stdout=%q res=%v",
				res.Error, res.Stdout, res.Result)
		}
	})
}

func TestRunCodeExecGitAllowedInsideWorkspaceRoot(t *testing.T) {
	setConfiguredRoot("")
	t.Cleanup(func() {
		setConfiguredRoot("")
	})

	// Case 1: Repository rooted AT configuredRoot, queried from root and from a nested subdirectory.
	workspaceRepo := t.TempDir()
	runGitHelper(t, workspaceRepo, "init")
	mustWriteFile(t, filepath.Join(workspaceRepo, "inside.txt"), "inside-content\n")
	sub := filepath.Join(workspaceRepo, "sub", "dir")
	mustMkdirAll(t, sub)
	runGitHelper(t, workspaceRepo, "add", "inside.txt")
	runGitHelper(t, workspaceRepo, "commit", "-m", "Initial inside commit")

	for _, mode := range []string{"configured_root", "env_code_mode_cwd"} {
		t.Run("repo_at_root_"+mode, func(t *testing.T) {
			var cfgRoot string
			if mode == "configured_root" {
				cfgRoot = workspaceRepo
				t.Setenv("CODE_MODE_CWD", "")
			} else {
				t.Setenv("CODE_MODE_CWD", workspaceRepo)
			}
			for _, cwd := range []string{"", sub} {
				for _, ro := range []bool{true, false} {
					res := runCodeExec(ExecRequest{
						ConfiguredRoot: cfgRoot,
						Cwd:            cwd,
						ReadOnly:       ro,
						Code:           `({ status: git.status(), show: git.show("HEAD:inside.txt"), log: git.log(1) })`,
					})
					if res.Error != "" {
						t.Fatalf("cwd=%q readOnly=%v: expected git commands to succeed, got err=%q", cwd, ro, res.Error)
					}
					m, ok := res.Result.(map[string]any)
					if !ok {
						t.Fatalf("expected map result, got %T", res.Result)
					}
					if got, _ := m["show"].(string); !strings.Contains(got, "inside-content") {
						t.Fatalf("expected inside-content from git.show, got %q", got)
					}
					if got, _ := m["log"].(string); !strings.Contains(got, "Initial inside commit") {
						t.Fatalf("expected commit message from git.log, got %q", got)
					}
				}
			}
		})
	}

	// Case 2: Repository rooted INSIDE configuredRoot (nested repo).
	outerWorkspace := t.TempDir()
	childRepo := filepath.Join(outerWorkspace, "child-repo")
	mustMkdirAll(t, childRepo)
	runGitHelper(t, childRepo, "init")
	mustWriteFile(t, filepath.Join(childRepo, "child.txt"), "child-content\n")
	runGitHelper(t, childRepo, "add", "child.txt")
	runGitHelper(t, childRepo, "commit", "-m", "Child repo commit")

	t.Setenv("CODE_MODE_CWD", "")
	res := runCodeExec(ExecRequest{
		ConfiguredRoot: outerWorkspace,
		Cwd:            childRepo,
		ReadOnly:       true,
		Code:           `git.show("HEAD:child.txt")`,
	})
	if res.Error != "" {
		t.Fatalf("nested child repo failed: err=%q", res.Error)
	}
	if got, _ := res.Result.(string); !strings.Contains(got, "child-content") {
		t.Fatalf("expected child-content from nested repo, got %q", got)
	}
}

func TestFindGitConfigPathsAndGitSafeEnvCeiling(t *testing.T) {
	parentRepo := t.TempDir()
	runGitHelper(t, parentRepo, "init")
	allowed := filepath.Join(parentRepo, "allowed")
	nested := filepath.Join(allowed, "nested")
	outside := filepath.Join(t.TempDir(), "other")
	for _, d := range []string{nested, outside} {
		mustMkdirAll(t, d)
	}

	// Must not walk above allowed to find parentRepo/.git/config.
	if got := findGitConfigPaths(allowed, allowed); len(got) != 0 {
		t.Fatalf("expected no config paths at allowed boundary, got %v", got)
	}
	if got := findGitConfigPaths(nested, allowed); len(got) != 0 {
		t.Fatalf("expected no config paths from nested subdir bounded at allowed, got %v", got)
	}
	// Defensive: startDir outside boundaryRoot returns nil.
	if got := findGitConfigPaths(outside, allowed); len(got) != 0 {
		t.Fatalf("expected no config paths when startDir is outside boundaryRoot, got %v", got)
	}
	// When boundaryRoot is parentRepo, walking from nested finds parentRepo/.git/config.
	if got := findGitConfigPaths(nested, parentRepo); len(got) == 0 {
		t.Fatalf("expected parentRepo config paths when boundaryRoot is parentRepo, got nil")
	}

	// gitSafeEnv strips inherited GIT_CEILING_DIRECTORIES and sets ceilingDir when non-empty.
	t.Setenv("GIT_CEILING_DIRECTORIES", "/should/be/stripped")
	envWithCeiling := gitSafeEnv(nil, "/expected/ceiling")
	var ceilingVals []string
	for _, kv := range envWithCeiling {
		if strings.HasPrefix(kv, "GIT_CEILING_DIRECTORIES=") {
			ceilingVals = append(ceilingVals, kv)
		}
	}
	if len(ceilingVals) != 1 || ceilingVals[0] != "GIT_CEILING_DIRECTORIES=/expected/ceiling" {
		t.Fatalf("expected single GIT_CEILING_DIRECTORIES=/expected/ceiling, got %v", ceilingVals)
	}

	// When ceilingDir is empty (e.g. filesystem root '/'), GIT_CEILING_DIRECTORIES is omitted.
	envWithoutCeiling := gitSafeEnv(nil, "")
	for _, kv := range envWithoutCeiling {
		if strings.HasPrefix(kv, "GIT_CEILING_DIRECTORIES=") {
			t.Fatalf("expected GIT_CEILING_DIRECTORIES to be omitted when ceilingDir is empty, got %q", kv)
		}
	}
}

func TestRunCodeExecGitCoreWorktreeContainment(t *testing.T) {
	setConfiguredRoot("")
	t.Setenv("CODE_MODE_CWD", "")
	t.Cleanup(func() {
		setConfiguredRoot("")
	})

	const canarySecret = "INERT_CANARY_CORE_WORKTREE_42a9c1"

	initWorkspaceRepo := func(t *testing.T) (wsDir, outsideDir string) {
		t.Helper()
		base := t.TempDir()
		wsDir = filepath.Join(base, "ws")
		outsideDir = filepath.Join(base, "outside")
		for _, d := range []string{wsDir, outsideDir} {
			mustMkdirAll(t, d)
		}
		mustWriteFile(t, filepath.Join(outsideDir, "canary.txt"), canarySecret+"\n")
		runGitHelper(t, wsDir, "init")
		mustWriteFile(t, filepath.Join(wsDir, "canary.txt"), "")
		runGitHelper(t, wsDir, "add", "canary.txt")
		runGitHelper(t, wsDir, "commit", "-m", "initial")
		return wsDir, outsideDir
	}

	assertRejected := func(t *testing.T, wsDir string, wantErrSubstr string) {
		t.Helper()
		gitCalls := []struct {
			name string
			code string
		}{
			{name: "git.status", code: `print(git.status())`},
			{name: "git.diff", code: `print(git.diff())`},
			{name: "git.log", code: `print(git.log(1))`},
			{name: "git.show", code: `print(git.show("HEAD:canary.txt"))`},
		}
		for _, ro := range []bool{true, false} {
			for _, gc := range gitCalls {
				res := runCodeExec(ExecRequest{
					ConfiguredRoot: wsDir,
					ReadOnly:       ro,
					Code:           gc.code,
				})
				if res.Error == "" || !strings.Contains(res.Error, wantErrSubstr) {
					t.Fatalf("%s (readOnly=%v): expected error containing %q, got err=%q stdout=%q res=%v",
						gc.name, ro, wantErrSubstr, res.Error, res.Stdout, res.Result)
				}
				if strings.Contains(res.Stdout, canarySecret) || strings.Contains(res.Error, canarySecret) {
					t.Fatalf("%s (readOnly=%v): SECURITY FAILURE: leaked outside canary secret", gc.name, ro)
				}
			}
		}
	}

	t.Run("absolute_outside_in_git_config", func(t *testing.T) {
		wsDir, outsideDir := initWorkspaceRepo(t)
		runGitHelper(t, wsDir, "config", "core.worktree", outsideDir)
		assertRejected(t, wsDir, "core.worktree")
	})

	t.Run("relative_outside_in_git_config", func(t *testing.T) {
		wsDir, _ := initWorkspaceRepo(t)
		// Relative to wsDir/.git, ../../outside resolves to base/outside.
		runGitHelper(t, wsDir, "config", "core.worktree", filepath.Join("..", "..", "outside"))
		assertRejected(t, wsDir, "core.worktree")
	})

	t.Run("symlink_escaping_workspace_in_git_config", func(t *testing.T) {
		wsDir, outsideDir := initWorkspaceRepo(t)
		linkPath := filepath.Join(wsDir, "wt-link")
		mustSymlink(t, outsideDir, linkPath)
		// Relative to wsDir/.git, ../wt-link resolves through symlink to outsideDir.
		runGitHelper(t, wsDir, "config", "core.worktree", filepath.Join("..", "wt-link"))
		assertRejected(t, wsDir, "core.worktree")
	})

	t.Run("outside_in_config_worktree", func(t *testing.T) {
		wsDir, outsideDir := initWorkspaceRepo(t)
		runGitHelper(t, wsDir, "config", "extensions.worktreeConfig", "true")
		wtCfg := "[core]\n\tworktree = " + outsideDir + "\n"
		mustWriteFile(t, filepath.Join(wsDir, ".git", "config.worktree"), wtCfg)
		assertRejected(t, wsDir, "core.worktree")
	})

	t.Run("outside_in_include_path", func(t *testing.T) {
		wsDir, outsideDir := initWorkspaceRepo(t)
		incPath := filepath.Join(wsDir, ".git", "extra.cfg")
		mustWriteFile(t, incPath, "[core]\n\tworktree = "+outsideDir+"\n")
		runGitHelper(t, wsDir, "config", "include.path", "extra.cfg")
		assertRejected(t, wsDir, "core.worktree")
	})

	t.Run("outside_in_includeif_path", func(t *testing.T) {
		wsDir, outsideDir := initWorkspaceRepo(t)
		incPath := filepath.Join(wsDir, ".git", "cond.cfg")
		mustWriteFile(t, incPath, "[core]\n\tworktree = "+outsideDir+"\n")
		runGitHelper(t, wsDir, "config", "includeIf.gitdir:./.path", "cond.cfg")
		assertRejected(t, wsDir, "core.worktree")
	})

	setupTildeFilterRepo := func(t *testing.T) (wsDir, outsideDir, incPath, canaryFile, tildeUserPath string) {
		t.Helper()
		wsDir, outsideDir = initWorkspaceRepo(t)
		canaryFile = filepath.Join(t.TempDir(), "filter-canary")
		incPath = filepath.Join(wsDir, "inc.cfg")
		incCfg := fmt.Sprintf("[core]\n\tworktree = %s\n[filter \"marker\"]\n\tclean = touch %q && cat\n\trequired = true\n", outsideDir, canaryFile)
		mustWriteFile(t, incPath, incCfg)
		mustWriteFile(t, filepath.Join(wsDir, ".gitattributes"), "* filter=marker\n")
		mustWriteFile(t, filepath.Join(wsDir, "canary.txt"), "modified-to-trigger-filter\n")
		curUser, err := user.Current()
		if err != nil || curUser.Username == "" || curUser.HomeDir == "" {
			t.Skipf("cannot determine current user/home for tilde-user test: %v", err)
		}
		rel, err := filepath.Rel(curUser.HomeDir, incPath)
		if err != nil {
			t.Fatalf("failed to compute relative path from %q to %q: %v", curUser.HomeDir, incPath, err)
		}
		tildeUserPath = "~" + curUser.Username + "/" + filepath.ToSlash(rel)
		return wsDir, outsideDir, incPath, canaryFile, tildeUserPath
	}

	assertNoCanaryFile := func(t *testing.T, canaryFile string) {
		t.Helper()
		if _, err := os.Stat(canaryFile); err == nil {
			t.Fatalf("SECURITY FAILURE: git filter executed and created canary file %q", canaryFile)
		}
	}

	t.Run("tilde_user_in_include_path", func(t *testing.T) {
		wsDir, _, _, canaryFile, tildeUserPath := setupTildeFilterRepo(t)
		runGitHelper(t, wsDir, "config", "include.path", tildeUserPath)
		assertRejected(t, wsDir, "unsupported tilde user expansion")
		assertNoCanaryFile(t, canaryFile)
	})

	t.Run("tilde_user_in_includeif_path", func(t *testing.T) {
		wsDir, _, _, canaryFile, tildeUserPath := setupTildeFilterRepo(t)
		runGitHelper(t, wsDir, "config", "includeIf.gitdir:./.path", tildeUserPath)
		assertRejected(t, wsDir, "unsupported tilde user expansion")
		assertNoCanaryFile(t, canaryFile)
	})

	t.Run("tilde_user_in_nested_include_path", func(t *testing.T) {
		wsDir, _, _, canaryFile, tildeUserPath := setupTildeFilterRepo(t)
		outerPath := filepath.Join(wsDir, ".git", "outer.cfg")
		mustWriteFile(t, outerPath, "[include]\n\tpath = "+tildeUserPath+"\n")
		runGitHelper(t, wsDir, "config", "include.path", "outer.cfg")
		assertRejected(t, wsDir, "unsupported tilde user expansion")
		assertNoCanaryFile(t, canaryFile)
	})

	t.Run("tilde_user_with_leading_whitespace_in_include_path", func(t *testing.T) {
		wsDir, _, _, canaryFile, tildeUserPath := setupTildeFilterRepo(t)
		cfgPath := filepath.Join(wsDir, ".git", "config")
		cfgBytes := mustReadFile(t, cfgPath)
		extra := fmt.Sprintf("\n[include]\n\tpath = \" %s\"\n", tildeUserPath)
		mustWriteBytes(t, cfgPath, append(cfgBytes, []byte(extra)...))
		assertRejected(t, wsDir, "unsupported tilde user expansion")
		assertNoCanaryFile(t, canaryFile)
	})

	t.Run("unresolved_tilde_in_include_path", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			key  string
			val  string
		}{
			{name: "include_exact_tilde", key: "include.path", val: "~"},
			{name: "include_tilde_slash", key: "include.path", val: "~/extra.cfg"},
			{name: "includeif_exact_tilde", key: "includeIf.gitdir:./.path", val: "~"},
			{name: "includeif_tilde_slash", key: "includeIf.gitdir:./.path", val: "~/extra.cfg"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				wsDir, _ := initWorkspaceRepo(t)
				runGitHelper(t, wsDir, "config", tc.key, tc.val)
				t.Setenv("HOME", "")
				if home, err := os.UserHomeDir(); err == nil && home != "" {
					t.Skipf("os.UserHomeDir() resolved to %q even with empty HOME on this platform", home)
				}
				assertRejected(t, wsDir, "cannot resolve home directory")
			})
		}
	})

	t.Run("valid_tilde_slash_include_inside_workspace_allowed", func(t *testing.T) {
		wsDir, _ := initWorkspaceRepo(t)
		t.Setenv("HOME", wsDir)
		canaryFile := filepath.Join(t.TempDir(), "tilde-valid-canary")
		incCfg := fmt.Sprintf("[filter \"marker\"]\n\tclean = touch %q && cat\n\trequired = true\n", canaryFile)
		mustWriteFile(t, filepath.Join(wsDir, "in-ws.cfg"), incCfg)
		mustWriteFile(t, filepath.Join(wsDir, ".gitattributes"), "* filter=marker\n")
		mustWriteFile(t, filepath.Join(wsDir, "canary.txt"), "modified-in-ws\n")
		runGitHelper(t, wsDir, "config", "include.path", "~/in-ws.cfg")

		for _, ro := range []bool{true, false} {
			res := runCodeExec(ExecRequest{
				ConfiguredRoot: wsDir,
				ReadOnly:       ro,
				Code:           `git.status()`,
			})
			if res.Error != "" {
				t.Fatalf("valid ~/ include inside workspace failed (readOnly=%v): %s", ro, res.Error)
			}
		}
		assertNoCanaryFile(t, canaryFile)
	})

	t.Run("untrusted_gitfile_pointing_outside_workspace", func(t *testing.T) {
		base := t.TempDir()
		outsideRepo := filepath.Join(base, "outside-repo")
		wsDir := filepath.Join(base, "ws")
		for _, d := range []string{outsideRepo, wsDir} {
			mustMkdirAll(t, d)
		}
		runGitHelper(t, outsideRepo, "init")
		mustWriteFile(t, filepath.Join(outsideRepo, "canary.txt"), canarySecret+"\n")
		runGitHelper(t, outsideRepo, "add", "canary.txt")
		runGitHelper(t, outsideRepo, "commit", "-m", "outside commit")

		gitFileContent := "gitdir: " + filepath.Join(outsideRepo, ".git") + "\n"
		mustWriteFile(t, filepath.Join(wsDir, ".git"), gitFileContent)
		assertRejected(t, wsDir, "escapes workspace root")
	})

	t.Run("untrusted_dotgit_symlink_pointing_outside_workspace", func(t *testing.T) {
		base := t.TempDir()
		outsideRepo := filepath.Join(base, "outside-repo")
		wsDir := filepath.Join(base, "ws")
		for _, d := range []string{outsideRepo, wsDir} {
			mustMkdirAll(t, d)
		}
		runGitHelper(t, outsideRepo, "init")
		mustWriteFile(t, filepath.Join(outsideRepo, "canary.txt"), canarySecret+"\n")
		runGitHelper(t, outsideRepo, "add", "canary.txt")
		runGitHelper(t, outsideRepo, "commit", "-m", "outside commit")

		mustSymlink(t, filepath.Join(outsideRepo, ".git"), filepath.Join(wsDir, ".git"))
		assertRejected(t, wsDir, "escapes workspace root")
	})

	t.Run("valid_in_workspace_core_worktree_allowed", func(t *testing.T) {
		wsDir, _ := initWorkspaceRepo(t)
		inWt := filepath.Join(wsDir, "sub-worktree")
		mustMkdirAll(t, inWt)
		mustWriteFile(t, filepath.Join(inWt, "canary.txt"), "in-workspace-change\n")
		// Relative to wsDir/.git, ../sub-worktree resolves to wsDir/sub-worktree (inside wsDir).
		runGitHelper(t, wsDir, "config", "core.worktree", filepath.Join("..", "sub-worktree"))

		for _, ro := range []bool{true, false} {
			res := runCodeExec(ExecRequest{
				ConfiguredRoot: wsDir,
				ReadOnly:       ro,
				Code:           `({ status: git.status(), diff: git.diff() })`,
			})
			if res.Error != "" {
				t.Fatalf("valid relative in-workspace core.worktree failed (readOnly=%v): %s", ro, res.Error)
			}
			m, ok := res.Result.(map[string]any)
			if !ok {
				t.Fatalf("expected map result, got %T", res.Result)
			}
			if status, _ := m["status"].(string); !strings.Contains(status, "canary.txt") {
				t.Fatalf("expected canary.txt in status, got %q", status)
			}
			if diff, _ := m["diff"].(string); !strings.Contains(diff, "+in-workspace-change") {
				t.Fatalf("expected in-workspace-change in diff, got %q", diff)
			}
		}

		// Also verify absolute in-workspace core.worktree works.
		runGitHelper(t, wsDir, "config", "core.worktree", inWt)
		res := runCodeExec(ExecRequest{
			ConfiguredRoot: wsDir,
			ReadOnly:       true,
			Code:           `git.diff()`,
		})
		if res.Error != "" {
			t.Fatalf("valid absolute in-workspace core.worktree failed: %s", res.Error)
		}
		if got, _ := res.Result.(string); !strings.Contains(got, "+in-workspace-change") {
			t.Fatalf("expected in-workspace-change in diff, got %q", got)
		}
	})

	t.Run("valid_linked_worktree_inside_workspace_allowed", func(t *testing.T) {
		wsDir := t.TempDir()
		mainRepo := filepath.Join(wsDir, "main")
		wtDir := filepath.Join(wsDir, "linked-wt")
		mustMkdirAll(t, mainRepo)
		runGitHelper(t, mainRepo, "init")
		mustWriteFile(t, filepath.Join(mainRepo, "file.txt"), "v1\n")
		runGitHelper(t, mainRepo, "add", "file.txt")
		runGitHelper(t, mainRepo, "commit", "-m", "init")
		runGitHelper(t, mainRepo, "worktree", "add", "-b", "wt-branch", wtDir)
		mustWriteFile(t, filepath.Join(wtDir, "file.txt"), "v2\n")

		res := runCodeExec(ExecRequest{
			ConfiguredRoot: wsDir,
			Cwd:            wtDir,
			ReadOnly:       true,
			Code:           `({ status: git.status(), diff: git.diff() })`,
		})
		if res.Error != "" {
			t.Fatalf("valid linked worktree inside workspace failed: %s", res.Error)
		}
		m, ok := res.Result.(map[string]any)
		if !ok {
			t.Fatalf("expected map result, got %T", res.Result)
		}
		if diff, _ := m["diff"].(string); !strings.Contains(diff, "+v2") {
			t.Fatalf("expected +v2 in linked worktree diff, got %q", diff)
		}
	})
}

func TestWritePathDirectAndInWorkspaceSymlink(t *testing.T) {
	base := t.TempDir()
	wsDir := filepath.Join(base, "ws")
	outsideDir := filepath.Join(base, "outside")
	for _, d := range []string{wsDir, outsideDir} {
		mustMkdirAll(t, d)
	}
	realFile := filepath.Join(wsDir, "real.txt")
	mustWriteFile(t, realFile, "before\n")
	mustSymlink(t, realFile, filepath.Join(wsDir, "in_ws_link.txt"))
	canaryPath := filepath.Join(outsideDir, "outside-canary.txt")
	const origCanary = "ORIGINAL_OUTSIDE_CONTENT"
	mustWriteFile(t, canaryPath, origCanary)
	mustSymlink(t, canaryPath, filepath.Join(wsDir, "escape_link.txt"))

	allowShell := false
	atomic := false

	// Legitimate in-workspace symlink resolves to real.txt inside workspace and succeeds.
	res := runCodeExec(ExecRequest{
		ConfiguredRoot: wsDir,
		Cwd:            wsDir,
		AllowShell:     &allowShell,
		Atomic:         &atomic,
		Code:           `fs.write("in_ws_link.txt", "after\n")`,
	})
	if res.Error != "" {
		t.Fatalf("expected in-workspace symlink write to succeed, got err=%q", res.Error)
	}
	got, err := os.ReadFile(realFile)
	if err != nil || string(got) != "after\n" {
		t.Fatalf("real.txt = %q err=%v, want %q", string(got), err, "after\n")
	}

	// Escaping symlink must fail and leave outside canary untouched.
	res = runCodeExec(ExecRequest{
		ConfiguredRoot: wsDir,
		Cwd:            wsDir,
		AllowShell:     &allowShell,
		Atomic:         &atomic,
		Code:           `fs.write("escape_link.txt", "PWNED\n")`,
	})
	if res.Error == "" {
		t.Fatalf("expected error writing through escaping symlink, got nil")
	}
	gotCanary, err := os.ReadFile(canaryPath)
	if err != nil || string(gotCanary) != origCanary {
		t.Fatalf("outside canary modified! got %q err=%v", string(gotCanary), err)
	}
}

func TestCommitStagedSymlinkSwapTOCTOU(t *testing.T) {
	const origCanary = "ORIGINAL_OUTSIDE_CONTENT"

	t.Run("leaf_symlink_swap", func(t *testing.T) {
		base := t.TempDir()
		wsDir := filepath.Join(base, "ws")
		outsideDir := filepath.Join(base, "outside")
		for _, d := range []string{wsDir, outsideDir} {
			mustMkdirAll(t, d)
		}
		canaryPath := filepath.Join(outsideDir, "outside-canary.txt")
		mustWriteFile(t, canaryPath, origCanary)
		stagedLink := filepath.Join(base, "staged-link")
		mustSymlink(t, canaryPath, stagedLink)
		targetPath := filepath.Join(wsDir, "target.txt")
		mustWriteFile(t, targetPath, "initial\n")
		pad0Path := filepath.Join(wsDir, "pad_000.txt")
		// target.txt is index 400; with <=8 parallel workers, if pad_350.txt does
		// not exist yet after os.Rename returns, target.txt has not been claimed yet.
		pad350Path := filepath.Join(wsDir, "pad_350.txt")

		stopSwap := make(chan struct{})
		swapDone := make(chan bool, 1)
		go func() {
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				select {
				case <-stopSwap:
					swapDone <- false
					return
				default:
				}
				if _, err := os.Stat(pad0Path); err == nil {
					if err := os.Rename(stagedLink, targetPath); err == nil {
						_, err350 := os.Stat(pad350Path)
						swapDone <- os.IsNotExist(err350)
						return
					}
				}
				time.Sleep(100 * time.Microsecond)
			}
			swapDone <- false
		}()

		allowShell := false
		atomic := true
		code := `
			for (var i = 0; i < 400; i++) {
				var name = "pad_" + ("000" + i).slice(-3) + ".txt";
				fs.write(name, "padding-" + i + "\n");
			}
			fs.write("target.txt", "OVERWRITTEN_OUTSIDE\n");
		`
		res := runCodeExec(ExecRequest{
			ConfiguredRoot: wsDir,
			Cwd:            wsDir,
			AllowShell:     &allowShell,
			Atomic:         &atomic,
			Code:           code,
		})
		close(stopSwap)
		swapped := <-swapDone

		gotCanary, err := os.ReadFile(canaryPath)
		if err != nil {
			t.Fatalf("read canary: %v", err)
		}
		if string(gotCanary) != origCanary {
			t.Fatalf("SECURITY FAILURE: outside canary overwritten! got %q, want %q", string(gotCanary), origCanary)
		}
		if swapped && res.Error == "" {
			t.Fatalf("expected error when target.txt was swapped to symlink during commitStaged, got nil")
		}
	})

	t.Run("parent_dir_symlink_swap", func(t *testing.T) {
		base := t.TempDir()
		wsDir := filepath.Join(base, "ws")
		subDir := filepath.Join(wsDir, "sub")
		outsideDir := filepath.Join(base, "outside")
		for _, d := range []string{subDir, outsideDir} {
			mustMkdirAll(t, d)
		}
		canaryPath := filepath.Join(outsideDir, "outside-canary.txt")
		mustWriteFile(t, canaryPath, origCanary)
		pad0Path := filepath.Join(wsDir, "pad_000.txt")

		stopSwap := make(chan struct{})
		swapDone := make(chan bool, 1)
		go func() {
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				select {
				case <-stopSwap:
					swapDone <- false
					return
				default:
				}
				if _, err := os.Stat(pad0Path); err == nil {
					if err := os.Remove(subDir); err == nil {
						if err := os.Symlink(outsideDir, subDir); err == nil {
							swapDone <- true
							return
						}
					}
				}
				time.Sleep(100 * time.Microsecond)
			}
			swapDone <- false
		}()

		allowShell := false
		atomic := true
		code := `
			for (var i = 0; i < 400; i++) {
				var name = "pad_" + ("000" + i).slice(-3) + ".txt";
				fs.write(name, "padding-" + i + "\n");
			}
			fs.write("sub/outside-canary.txt", "OVERWRITTEN_VIA_DIR_SWAP\n");
		`
		res := runCodeExec(ExecRequest{
			ConfiguredRoot: wsDir,
			Cwd:            wsDir,
			AllowShell:     &allowShell,
			Atomic:         &atomic,
			Code:           code,
		})
		close(stopSwap)
		swapped := <-swapDone

		gotCanary, err := os.ReadFile(canaryPath)
		if err != nil {
			t.Fatalf("read canary: %v", err)
		}
		if string(gotCanary) != origCanary {
			t.Fatalf("SECURITY FAILURE: outside canary overwritten via parent dir swap! got %q, want %q", string(gotCanary), origCanary)
		}
		if swapped && res.Error == "" {
			t.Fatalf("expected error when parent dir was swapped to symlink during commitStaged, got nil")
		}
	})
}

func TestRevertAllPinnedRootRejectsParentSymlinkSwap(t *testing.T) {
	base := t.TempDir()
	wsDir := filepath.Join(base, "ws")
	subDir := filepath.Join(wsDir, "sub")
	outsideDir := filepath.Join(base, "outside")
	for _, d := range []string{subDir, outsideDir} {
		mustMkdirAll(t, d)
	}
	realWS, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	canaryPath := filepath.Join(outsideDir, "created.txt")
	const origCanary = "ORIGINAL_OUTSIDE_CONTENT"
	mustWriteFile(t, canaryPath, origCanary)

	targetAbs := filepath.Join(realWS, "sub", "created.txt")
	mustWriteFile(t, targetAbs, "temp")

	sb := &sandbox{
		root:            realWS,
		realRoot:        realWS,
		ctx:             context.Background(),
		originals:       map[string]origFileSnap{targetAbs: {existed: false}},
		originalOrder:   []string{"sub/created.txt"},
		absByRel:        map[string]string{"sub/created.txt": targetAbs},
		committedOnDisk: map[string]bool{targetAbs: true},
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}

	// Swap ws/sub to a symlink pointing outside before revertAll runs.
	if err := os.RemoveAll(filepath.Join(realWS, "sub")); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, outsideDir, filepath.Join(realWS, "sub"))

	_, rerr := sb.revertAll()
	if rerr == nil {
		t.Fatalf("expected revertAll to fail when parent dir was swapped to escaping symlink")
	}
	gotCanary, err := os.ReadFile(canaryPath)
	if err != nil || string(gotCanary) != origCanary {
		t.Fatalf("SECURITY FAILURE: outside canary removed or altered by revertAll! got=%q err=%v", string(gotCanary), err)
	}
}

func TestRevertAllPinnedRootInWorkspaceSymlinkSwaps(t *testing.T) {
	newPinnedSandbox := func(t *testing.T, realWS string) *sandbox {
		t.Helper()
		pinned, err := safepath.OpenRoot(realWS)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		t.Cleanup(func() { _ = pinned.Close() })
		return &sandbox{
			root:            realWS,
			realRoot:        realWS,
			pinnedRoot:      pinned,
			ctx:             context.Background(),
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			ledger:          newExecLedger(),
		}
	}

	t.Run("existing_file_leaf_swapped_to_in_workspace_target", func(t *testing.T) {
		wsDir := t.TempDir()
		realWS, err := filepath.EvalSymlinks(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		mustMkdirAll(t, filepath.Join(realWS, "dir"))
		origFile := filepath.Join(realWS, "dir", "edited.txt")
		victimFile := filepath.Join(realWS, "victim.txt")
		mustWriteFile(t, origFile, "ORIGINAL_CONTENT")
		mustWriteFile(t, victimFile, "VICTIM_CONTENT")

		sb := newPinnedSandbox(t, realWS)
		abs, rel, err := sb.resolvePath("dir/edited.txt")
		if err != nil {
			t.Fatalf("resolvePath: %v", err)
		}
		if err := sb.stageWrite(abs, rel, []byte("EDITED_CONTENT")); err != nil {
			t.Fatalf("stageWrite: %v", err)
		}

		// Replace committed file with an in-workspace symlink to victim.txt.
		if err := os.Remove(origFile); err != nil {
			t.Fatal(err)
		}
		mustSymlink(t, victimFile, origFile)

		_, rerr := sb.revertAll()
		if rerr == nil || !strings.Contains(rerr.Error(), "refusing to follow symlink") {
			t.Fatalf("expected revertAll to reject leaf symlink swap, got: %v", rerr)
		}
		gotVictim, err := os.ReadFile(victimFile)
		if err != nil || string(gotVictim) != "VICTIM_CONTENT" {
			t.Fatalf("SECURITY FAILURE: in-workspace victim overwritten via leaf symlink swap! got=%q err=%v", string(gotVictim), err)
		}
	})

	t.Run("existing_file_parent_swapped_to_in_workspace_dir", func(t *testing.T) {
		wsDir := t.TempDir()
		realWS, err := filepath.EvalSymlinks(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		mustMkdirAll(t, filepath.Join(realWS, "dir"))
		mustMkdirAll(t, filepath.Join(realWS, "other"))
		origFile := filepath.Join(realWS, "dir", "edited.txt")
		victimFile := filepath.Join(realWS, "other", "edited.txt")
		mustWriteFile(t, origFile, "ORIGINAL_CONTENT")
		mustWriteFile(t, victimFile, "VICTIM_CONTENT")

		sb := newPinnedSandbox(t, realWS)
		abs, rel, err := sb.resolvePath("dir/edited.txt")
		if err != nil {
			t.Fatalf("resolvePath: %v", err)
		}
		if err := sb.stageWrite(abs, rel, []byte("EDITED_CONTENT")); err != nil {
			t.Fatalf("stageWrite: %v", err)
		}

		// Replace parent dir with an in-workspace symlink to other/.
		if err := os.RemoveAll(filepath.Join(realWS, "dir")); err != nil {
			t.Fatal(err)
		}
		mustSymlink(t, filepath.Join(realWS, "other"), filepath.Join(realWS, "dir"))

		_, rerr := sb.revertAll()
		if rerr == nil || !strings.Contains(rerr.Error(), "refusing to follow symlink") {
			t.Fatalf("expected revertAll to reject parent symlink swap, got: %v", rerr)
		}
		gotVictim, err := os.ReadFile(victimFile)
		if err != nil || string(gotVictim) != "VICTIM_CONTENT" {
			t.Fatalf("SECURITY FAILURE: in-workspace victim overwritten via parent symlink swap! got=%q err=%v", string(gotVictim), err)
		}
	})

	t.Run("created_file_leaf_swapped_to_in_workspace_target", func(t *testing.T) {
		wsDir := t.TempDir()
		realWS, err := filepath.EvalSymlinks(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		mustMkdirAll(t, filepath.Join(realWS, "dir"))
		createdFile := filepath.Join(realWS, "dir", "created.txt")
		victimFile := filepath.Join(realWS, "victim.txt")
		mustWriteFile(t, victimFile, "VICTIM_CONTENT")

		sb := newPinnedSandbox(t, realWS)
		abs, rel, err := sb.resolvePath("dir/created.txt")
		if err != nil {
			t.Fatalf("resolvePath: %v", err)
		}
		if err := sb.stageWrite(abs, rel, []byte("NEW_CONTENT")); err != nil {
			t.Fatalf("stageWrite: %v", err)
		}

		// Replace newly created file with an in-workspace symlink to victim.txt.
		if err := os.Remove(createdFile); err != nil {
			t.Fatal(err)
		}
		mustSymlink(t, victimFile, createdFile)

		_, rerr := sb.revertAll()
		if rerr != nil {
			t.Fatalf("expected revertAll to unlink only the symlink entry, got error: %v", rerr)
		}
		if _, err := os.Lstat(createdFile); !os.IsNotExist(err) {
			t.Fatalf("expected symlink entry %q to be removed, lstat err=%v", createdFile, err)
		}
		gotVictim, err := os.ReadFile(victimFile)
		if err != nil || string(gotVictim) != "VICTIM_CONTENT" {
			t.Fatalf("SECURITY FAILURE: in-workspace victim deleted or altered via leaf symlink swap! got=%q err=%v", string(gotVictim), err)
		}
	})

	t.Run("created_file_parent_swapped_to_in_workspace_dir", func(t *testing.T) {
		wsDir := t.TempDir()
		realWS, err := filepath.EvalSymlinks(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		mustMkdirAll(t, filepath.Join(realWS, "dir"))
		mustMkdirAll(t, filepath.Join(realWS, "other"))
		victimFile := filepath.Join(realWS, "other", "created.txt")
		mustWriteFile(t, victimFile, "VICTIM_CONTENT")

		sb := newPinnedSandbox(t, realWS)
		abs, rel, err := sb.resolvePath("dir/created.txt")
		if err != nil {
			t.Fatalf("resolvePath: %v", err)
		}
		if err := sb.stageWrite(abs, rel, []byte("NEW_CONTENT")); err != nil {
			t.Fatalf("stageWrite: %v", err)
		}

		// Replace parent dir with an in-workspace symlink to other/.
		if err := os.RemoveAll(filepath.Join(realWS, "dir")); err != nil {
			t.Fatal(err)
		}
		mustSymlink(t, filepath.Join(realWS, "other"), filepath.Join(realWS, "dir"))

		_, rerr := sb.revertAll()
		if rerr == nil {
			t.Fatalf("expected revertAll to reject parent symlink swap for created file")
		}
		gotVictim, err := os.ReadFile(victimFile)
		if err != nil || string(gotVictim) != "VICTIM_CONTENT" {
			t.Fatalf("SECURITY FAILURE: in-workspace victim deleted or altered via parent symlink swap! got=%q err=%v", string(gotVictim), err)
		}
	})
}

func isOpaqueOutputID(id string) bool {
	if !strings.HasPrefix(id, "out_") {
		return false
	}
	hexPart := strings.TrimPrefix(id, "out_")
	if len(hexPart) != 32 {
		return false
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func TestOutputIdCacheScopingAndContainment(t *testing.T) {
	prevRoot := getConfiguredRoot()
	prevSess := getServerDefaultSession()
	setConfiguredRoot("")
	setServerDefaultSession("")
	t.Cleanup(func() {
		setConfiguredRoot(prevRoot)
		setServerDefaultSession(prevSess)
	})

	parent := t.TempDir()
	allowed := filepath.Join(parent, "allowed")
	wsA := filepath.Join(allowed, "wsA")
	wsB := filepath.Join(allowed, "wsB")
	outside := filepath.Join(parent, "outside")
	for _, d := range []string{allowed, wsA, wsB, outside} {
		mustMkdirAll(t, d)
	}
	symlinkOutside := filepath.Join(allowed, "link-out")
	mustSymlink(t, outside, symlinkOutside)
	symlinkInside := filepath.Join(allowed, "link-wsA")
	mustSymlink(t, wsA, symlinkInside)

	// 1. Produce truncated output in exec-sess / wsA and verify opaque non-sequential IDs.
	const canary = "CANARY_OUTPUT_MARKER"
	produce := func(sessID, cwd string) ExecResult {
		t.Helper()
		res := runCodeExec(ExecRequest{
			ConfiguredRoot: allowed,
			SessionId:      sessID,
			Cwd:            cwd,
			MaxOutByte:     256,
			Code:           `console.log(Array(25).fill("CANARY_OUTPUT_MARKER").join("\n"));`,
		})
		if res.Error != "" {
			t.Fatalf("produce error: %s", res.Error)
		}
		if !res.Truncated || res.OutputId == "" {
			t.Fatalf("expected truncated output with outputId, got truncated=%v id=%q", res.Truncated, res.OutputId)
		}
		return res
	}

	r1 := produce("exec-sess", wsA)
	r2 := produce("exec-sess", wsA)
	if !isOpaqueOutputID(r1.OutputId) || !isOpaqueOutputID(r2.OutputId) {
		t.Fatalf("expected opaque crypto/rand outputIds (out_<32-hex>), got %q and %q", r1.OutputId, r2.OutputId)
	}
	if r1.OutputId == r2.OutputId {
		t.Fatalf("expected distinct outputIds across calls, got duplicate %q", r1.OutputId)
	}

	// 2. Cross-session read is blocked even in the same workspace.
	crossSess := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      "read-sess",
		Cwd:            wsA,
		OutputId:       r1.OutputId,
		OutputOffset:   0,
	})
	if crossSess.Error == "" || strings.Contains(crossSess.Stdout, canary) {
		t.Fatalf("SECURITY FAILURE: cross-session outputId read succeeded: err=%q stdout=%q", crossSess.Error, crossSess.Stdout)
	}

	// 3. Cross-workspace read in the same session is blocked.
	crossWS := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      "exec-sess",
		Cwd:            wsB,
		OutputId:       r1.OutputId,
		OutputOffset:   0,
	})
	if crossWS.Error == "" || strings.Contains(crossWS.Stdout, canary) {
		t.Fatalf("SECURITY FAILURE: cross-workspace outputId read succeeded: err=%q stdout=%q", crossWS.Error, crossWS.Stdout)
	}

	// 4. Outside-root cwd (direct, ../ traversal, and symlink outside) is rejected with containment error.
	for _, tc := range []struct {
		name string
		cwd  string
	}{
		{"outside_dir", outside},
		{"dotdot_traversal", filepath.Join(allowed, "..", "outside")},
		{"symlink_outside", symlinkOutside},
	} {
		outRead := runCodeExec(ExecRequest{
			ConfiguredRoot: allowed,
			ReadOnly:       true,
			SessionId:      "exec-sess",
			Cwd:            tc.cwd,
			OutputId:       r1.OutputId,
			OutputOffset:   0,
		})
		if outRead.Error == "" || !strings.Contains(outRead.Error, "escapes configured workspace root") {
			t.Fatalf("%s: expected containment error, got err=%q stdout=%q", tc.name, outRead.Error, outRead.Stdout)
		}
		if strings.Contains(outRead.Stdout, canary) {
			t.Fatalf("%s: leaked canary in stdout", tc.name)
		}
		if outRead.resolvedCwd != "" {
			t.Fatalf("%s: expected empty resolvedCwd on containment error, got %q", tc.name, outRead.resolvedCwd)
		}
	}

	// 5. Same-session, same canonical workspace root (direct and via inside symlink) succeeds.
	for _, cwd := range []string{wsA, symlinkInside} {
		okRead := runCodeExec(ExecRequest{
			ConfiguredRoot: allowed,
			ReadOnly:       true,
			SessionId:      "exec-sess",
			Cwd:            cwd,
			OutputId:       r1.OutputId,
			OutputOffset:   0,
		})
		if okRead.Error != "" || !strings.Contains(okRead.Stdout, canary) {
			t.Fatalf("same-session continuation (cwd=%q) failed: err=%q stdout=%q", cwd, okRead.Error, okRead.Stdout)
		}
	}

	// 6. Omitting cwd on code_read({ outputId }) resolves via sticky session cwd or -cwd.
	stickySess := "sticky-output-sess-" + t.Name()
	prime := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      stickySess,
		Cwd:            wsA,
		Code:           `1`,
	})
	if prime.Error != "" {
		t.Fatalf("prime sticky session error: %s", prime.Error)
	}
	rSticky := produce(stickySess, wsA)
	stickyRead := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      stickySess,
		OutputId:       rSticky.OutputId,
		OutputOffset:   0,
	})
	if stickyRead.Error != "" || !strings.Contains(stickyRead.Stdout, canary) {
		t.Fatalf("sticky-cwd continuation failed: err=%q stdout=%q", stickyRead.Error, stickyRead.Stdout)
	}

	rRoot := produce("root-default-sess-"+t.Name(), allowed)
	rootRead := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      "root-default-sess-" + t.Name(),
		OutputId:       rRoot.OutputId,
		OutputOffset:   0,
	})
	if rootRead.Error != "" || !strings.Contains(rootRead.Stdout, canary) {
		t.Fatalf("configured-root default cwd continuation failed: err=%q stdout=%q", rootRead.Error, rootRead.Stdout)
	}

	// 7. Stateless (empty sessionId) entries match only empty sessionId + same canonical workspace root.
	rStateless := produce("", wsA)
	if named := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      "exec-sess",
		Cwd:            wsA,
		OutputId:       rStateless.OutputId,
	}); named.Error == "" || strings.Contains(named.Stdout, canary) {
		t.Fatalf("named session should not read stateless outputId: err=%q", named.Error)
	}
	if otherWS := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		Cwd:            wsB,
		OutputId:       rStateless.OutputId,
	}); otherWS.Error == "" || strings.Contains(otherWS.Stdout, canary) {
		t.Fatalf("stateless call in other workspace should not read outputId: err=%q", otherWS.Error)
	}
	if sameStateless := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		Cwd:            wsA,
		OutputId:       rStateless.OutputId,
	}); sameStateless.Error != "" || !strings.Contains(sameStateless.Stdout, canary) {
		t.Fatalf("same stateless workspace continuation failed: err=%q stdout=%q", sameStateless.Error, sameStateless.Stdout)
	}

	// 8. sh.check outputId is also scoped by session and canonical workspace root.
	rChk := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		SessionId:      "chk-sess-" + t.Name(),
		Cwd:            wsA,
		Code:           `sh.check("printf 'CHK_CANARY_SECRET\\n'; exit 2");`,
	})
	if rChk.Error != "" {
		t.Fatalf("sh.check error: %s", rChk.Error)
	}
	chkID, _ := rChk.Result.(map[string]any)["outputId"].(string)
	if !isOpaqueOutputID(chkID) {
		t.Fatalf("expected opaque sh.check outputId, got %q", chkID)
	}
	if badChk := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      "other-sess",
		Cwd:            wsA,
		OutputId:       chkID,
	}); badChk.Error == "" || strings.Contains(badChk.Stdout, "CHK_CANARY_SECRET") {
		t.Fatalf("cross-session sh.check outputId read should fail: err=%q", badChk.Error)
	}
	if badChkWS := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      "chk-sess-" + t.Name(),
		Cwd:            wsB,
		OutputId:       chkID,
	}); badChkWS.Error == "" || strings.Contains(badChkWS.Stdout, "CHK_CANARY_SECRET") {
		t.Fatalf("cross-workspace sh.check outputId read should fail: err=%q", badChkWS.Error)
	}
	// Combining outputId with resetSession must fail fast without allocating ro: or resetting rw:.
	roKey := sessionPoolKey("chk-sess-"+t.Name(), true)
	if badReset := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      "chk-sess-" + t.Name(),
		ResetSession:   true,
		OutputId:       chkID,
	}); badReset.Error == "" || !strings.Contains(badReset.Error, "outputId cannot be combined") {
		t.Fatalf("expected conflict error when combining outputId with resetSession, got: err=%q stdout=%q", badReset.Error, badReset.Stdout)
	}
	// Pure code_read({ outputId, sessionId }) without Cwd must resolve rw: sticky cwd
	// without allocating a ro: session VM or resetting an existing rw: session.
	if okNoCwd := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      "chk-sess-" + t.Name(),
		OutputId:       chkID,
	}); okNoCwd.Error != "" || !strings.Contains(okNoCwd.Stdout, "CHK_CANARY_SECRET") {
		t.Fatalf("outputId continuation without Cwd failed: err=%q stdout=%q", okNoCwd.Error, okNoCwd.Stdout)
	}
	globalSessionPool.mu.Lock()
	_, createdRO := globalSessionPool.sessions[roKey]
	globalSessionPool.mu.Unlock()
	if createdRO {
		t.Fatalf("outputId continuation unexpectedly allocated ro session %q", roKey)
	}
	// Hint omits default sessionId/cwd when matched by configuredRoot or session cwd, and includes explicit cwd otherwise.
	prevDefSess := getServerDefaultSession()
	prevHintRoot := getConfiguredRoot()
	setServerDefaultSession("default-s")
	setConfiguredRoot(wsA)
	t.Cleanup(func() {
		setServerDefaultSession(prevDefSess)
		setConfiguredRoot(prevHintRoot)
	})
	canonA, _ := resolveCanonicalDir(wsA)
	canonB, _ := resolveCanonicalDir(wsB)
	if got := formatOutputContinuationHint(ExecResult{OutputId: "out_x", NextOffset: 10, SessionId: "default-s", resolvedCwd: canonA}); got != `code_read({ outputId: "out_x", outputOffset: 10 })` {
		t.Fatalf("default hint mismatch: %s", got)
	}
	if got := formatOutputContinuationHint(ExecResult{OutputId: "out_x", NextOffset: 10, SessionId: "custom-s", resolvedCwd: canonB}); !strings.Contains(got, `sessionId: "custom-s"`) || !strings.Contains(got, fmt.Sprintf(`cwd: %q`, canonB)) {
		t.Fatalf("non-default hint missing sessionId/cwd: %s", got)
	}
	// Without configuredRoot or session cwd, continuation hint must always include explicit cwd.
	setConfiguredRoot("")
	if got := formatOutputContinuationHint(ExecResult{OutputId: "out_x", NextOffset: 10, resolvedCwd: canonA}); !strings.Contains(got, fmt.Sprintf(`cwd: %q`, canonA)) {
		t.Fatalf("stateless hint without configuredRoot missing cwd: %s", got)
	}
	if okChk := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      "chk-sess-" + t.Name(),
		Cwd:            wsA,
		OutputId:       chkID,
	}); okChk.Error != "" || !strings.Contains(okChk.Stdout, "CHK_CANARY_SECRET") {
		t.Fatalf("same-session sh.check outputId continuation failed: err=%q stdout=%q", okChk.Error, okChk.Stdout)
	}
}

func TestPinnedRootReadWalkZipContainment(t *testing.T) {
	parent := t.TempDir()
	ws := filepath.Join(parent, "ws")
	outside := filepath.Join(parent, "outside")
	sub := filepath.Join(ws, "sub")
	for _, d := range []string{sub, outside} {
		mustMkdirAll(t, d)
	}
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}

	mustWriteFile(t, filepath.Join(sub, "ok.txt"), "hello\nworld\n")
	outsideFile := filepath.Join(outside, "secret.txt")
	mustWriteFile(t, outsideFile, "OUTSIDE_SECRET_LINE\n")

	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	w, err := zw.Create("inside.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("OUTSIDE_ZIP_SECRET")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	outsideZip := filepath.Join(outside, "secret.zip")
	if err := os.WriteFile(outsideZip, zipBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	// Intermediate directory symlink and leaf file symlink inside workspace pointing outside.
	escapeDir := filepath.Join(realWS, "escape_dir")
	mustSymlink(t, outside, escapeDir)
	leafLink := filepath.Join(realWS, "sub", "leaf_link.txt")
	mustSymlink(t, outsideFile, leafLink)

	// Verify code_read (ReadOnly: true) initializes pinnedRoot and works normally.
	res := runCodeExec(ExecRequest{
		Cwd:      realWS,
		ReadOnly: true,
		Code:     `fs.read("sub/ok.txt")`,
	})
	if res.Error != "" || res.Result != "hello\nworld\n" {
		t.Fatalf("code_read normal read failed: err=%q res=%v", res.Error, res.Result)
	}

	pinnedRoot, err := safepath.OpenRoot(realWS)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer pinnedRoot.Close()

	sb := &sandbox{
		root:       realWS,
		realRoot:   realWS,
		pinnedRoot: pinnedRoot,
		readOnly:   true,
		ctx:        context.Background(),
		staged:     make(map[string][]byte),
		ledger:     newExecLedger(),
	}
	defer sb.closeZipCache()

	// Simulate TOCTOU symlink swaps by passing un-re-resolved paths through escape_dir and leaf_link.txt
	// directly to all sandbox read/stat/smart-read/batch-read/zip/walk entrypoints.
	viaDirFile := filepath.Join(escapeDir, "secret.txt")
	viaDirZip := filepath.Join(escapeDir, "secret.zip")

	for _, target := range []string{viaDirFile, leafLink} {
		if data, err := sb.readDiskFileBoundedInto(target, nil, 0); err == nil {
			t.Fatalf("readDiskFileBoundedInto(%q) unexpectedly succeeded: %q", target, string(data))
		}
		if data, _, _, err := sb.readDiskFileForScanInto(target, nil, 0); err == nil {
			t.Fatalf("readDiskFileForScanInto(%q) unexpectedly succeeded: %q", target, string(data))
		}
		if text, _, err := sb.readFileLineRange(target, 1, 5, true, lineRangePlain); err == nil {
			t.Fatalf("readFileLineRange(%q) unexpectedly succeeded: %q", target, text)
		}
		if lines, ok := sb.countFileLinesForStat(target, maxStatLineCountBytes); ok {
			t.Fatalf("countFileLinesForStat(%q) unexpectedly succeeded: lines=%d", target, lines)
		}
		if entry, err := sb.readSmartEntry(target, "x.txt", readSmartOptions{MaxBytes: 1024}, 1024); err == nil {
			t.Fatalf("readSmartEntry(%q) unexpectedly succeeded: %+v", target, entry)
		}
		if entry, err := sb.readSmartEntryMetadataOnly(target, "x.txt", readSmartOptions{}); err == nil {
			t.Fatalf("readSmartEntryMetadataOnly(%q) unexpectedly succeeded: %+v", target, entry)
		}
		if data, _, _, _, _, err := readFileWithCapInto(sb, target, nil, 1024); err == nil {
			t.Fatalf("readFileWithCapInto(%q) unexpectedly succeeded: %q", target, string(data))
		}
	}

	if za, err := sb.getZipArchive(viaDirZip); err == nil {
		t.Fatalf("getZipArchive(%q) unexpectedly succeeded: %+v", viaDirZip, za)
	}

	// Directory walk helper must reject symlinked directory and yield no entries.
	var escapeCount int
	streamWalkDirEntries(sb, escapeDir, nil, func(_ []byte, _ walkEntryKind) bool {
		escapeCount++
		return true
	})
	if escapeCount != 0 {
		t.Fatalf("streamWalkDirEntries(escapeDir) unexpectedly yielded %d entries", escapeCount)
	}
	// Legitimate workspace directory walk succeeds via pinnedRoot.
	var subCount int
	streamWalkDirEntries(sb, filepath.Join(realWS, "sub"), nil, func(_ []byte, _ walkEntryKind) bool {
		subCount++
		return true
	})
	if subCount == 0 {
		t.Fatalf("streamWalkDirEntries(sub) yielded no entries")
	}
}

func TestFsStatAndSwappedGrepArgsPinnedRootContainment(t *testing.T) {
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(ws, "sub"), outside} {
		mustMkdirAll(t, d)
	}
	mustWriteFile(t, filepath.Join(ws, "sub", "real.txt"), "hello\nworld\n")
	mustSymlink(t, filepath.Join(ws, "sub", "real.txt"), filepath.Join(ws, "sub", "in_ws_link.txt"))
	mustWriteFile(t, filepath.Join(outside, "secret.txt"), "TOP_SECRET_HOST_DATA\n")

	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Valid workspace paths (file, dir, ".", in-workspace symlink) continue working.
	res := runCodeExec(ExecRequest{
		Cwd:      realWS,
		ReadOnly: true,
		Code: `({
			root: fs.stat("."),
			dir: fs.stat("sub"),
			file: fs.stat("sub/real.txt"),
			link: fs.stat("sub/in_ws_link.txt"),
			missing: fs.stat("sub/nope.txt"),
		})`,
	})
	if res.Error != "" {
		t.Fatalf("fs.stat valid paths error: %s", res.Error)
	}
	m, ok := res.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected result type %T", res.Result)
	}
	for _, tc := range []struct {
		key    string
		exists bool
		isDir  bool
	}{
		{"root", true, true},
		{"dir", true, true},
		{"file", true, false},
		{"link", true, false},
		{"missing", false, false},
	} {
		st, _ := m[tc.key].(map[string]any)
		if gotExists, _ := st["exists"].(bool); gotExists != tc.exists {
			t.Fatalf("stat[%s].exists = %v, want %v (full=%v)", tc.key, gotExists, tc.exists, st)
		}
		if tc.exists {
			if gotDir, _ := st["isDir"].(bool); gotDir != tc.isDir {
				t.Fatalf("stat[%s].isDir = %v, want %v (full=%v)", tc.key, gotDir, tc.isDir, st)
			}
		}
	}

	// 2. Simulate concurrent symlink swap after resolvePath: pinnedRoot must reject
	// both ancestor symlink swaps and leaf symlink swaps in lstatPath / fsStat / checkSwappedGrepArgs.
	escapeDir := filepath.Join(realWS, "escape_dir")
	mustSymlink(t, outside, escapeDir)
	leafLink := filepath.Join(realWS, "sub", "leaf_escape.txt")
	mustSymlink(t, filepath.Join(outside, "secret.txt"), leafLink)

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
		staged:     make(map[string][]byte),
		ledger:     newExecLedger(),
	}
	defer sb.closeZipCache()

	// Ancestor symlink swap must error in lstatPath.
	if info, err := sb.lstatPath(filepath.Join(escapeDir, "secret.txt")); err == nil {
		t.Fatalf("lstatPath through ancestor symlink unexpectedly succeeded: %+v", info)
	}
	// Leaf symlink swap returns ModeSymlink (never follows to outside target).
	if info, err := sb.lstatPath(leafLink); err == nil && info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("lstatPath on leaf symlink followed target: mode=%v", info.Mode())
	}

	// Verify checkSwappedGrepArgs still catches valid swapped args in workspace.
	swapRes := runCodeExec(ExecRequest{
		Cwd:      realWS,
		ReadOnly: true,
		Code:     `fs.grep("sub/real.txt", "NONEXISTENT_GLOB_PATTERN")`,
	})
	if swapRes.Error == "" || !strings.Contains(swapRes.Error, "arguments look swapped") {
		t.Fatalf("expected swapped-args TypeError for valid workspace file, got err=%q res=%v", swapRes.Error, swapRes.Result)
	}

	if runtime.GOOS != "linux" {
		return
	}

	// Simulate workspace root path replaced on disk after pinnedRoot was opened:
	// fs.stat and checkSwappedGrepArgs must NOT observe outside files via path-based os.Stat.
	wsMoved := filepath.Join(base, "ws_moved")
	if err := os.Rename(realWS, wsMoved); err != nil {
		t.Fatalf("rename ws: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Remove(realWS)
		_ = os.Rename(wsMoved, realWS)
	})
	mustSymlink(t, outside, realWS)

	// Path-based os.Stat(filepath.Join(realWS, "secret.txt")) would succeed on the
	// swapped symlink, but sb.lstatPath stays pinned to the original workspace FD.
	swappedSecret := filepath.Join(realWS, "secret.txt")
	if _, err := os.Stat(swappedSecret); err != nil {
		t.Fatalf("precondition failed: path-based os.Stat(%q) err=%v", swappedSecret, err)
	}
	if info, err := sb.lstatPath(swappedSecret); err == nil {
		t.Fatalf("sb.lstatPath(%q) leaked swapped external file: %+v", swappedSecret, info)
	}
	// checkSwappedGrepArgs must not panic (must not report swapped external file as existing).
	vm := goja.New()
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("checkSwappedGrepArgs leaked external file via swapped root: %v", r)
			}
		}()
		checkSwappedGrepArgs(vm, sb, searchCallOpts{globPat: "NO_MATCH", hasGlobArg: true}, nil, "secret.txt", "fs.grep", "fs.grep(regex, glob?)")
	}()
	// Original workspace file is still visible via pinnedRoot even though realWS on disk was swapped.
	if info, err := sb.lstatPath(filepath.Join(realWS, "sub", "real.txt")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("sb.lstatPath(original file) = (%v, %v), want regular file", info, err)
	}
}

func TestCommitRollbackAndTruthfulDiffs(t *testing.T) {
	t.Run("multi_file_atomic_edit_reverts_existing_file_on_readonly_failure", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0444 does not block root writes")
		}
		wsDir := t.TempDir()
		writablePath := filepath.Join(wsDir, "a.txt")
		readonlyPath := filepath.Join(wsDir, "ro.txt")
		mustWriteFile(t, writablePath, "original-a\n")
		mustWriteFile(t, readonlyPath, "original-ro\n")
		if err := os.Chmod(readonlyPath, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(readonlyPath, 0o644) })

		allowShell := false
		atomic := true
		res := runCodeExec(ExecRequest{
			ConfiguredRoot: wsDir,
			Cwd:            wsDir,
			AllowShell:     &allowShell,
			Atomic:         &atomic,
			Code: `
				fs.write("a.txt", "updated-a\n");
				fs.write("ro.txt", "updated-ro\n");
			`,
		})
		if res.Error == "" {
			t.Fatalf("expected atomic commit failure on read-only file, got nil error")
		}
		if !res.RolledBack {
			t.Fatalf("expected RolledBack=true after clean rollback, got %+v", res)
		}
		if len(res.EditedFiles) != 0 || len(res.Diffs) != 0 {
			t.Fatalf("expected empty EditedFiles and Diffs after clean rollback, got edited=%v diffs=%v", res.EditedFiles, res.Diffs)
		}
		gotA, err := os.ReadFile(writablePath)
		if err != nil || string(gotA) != "original-a\n" {
			t.Fatalf("a.txt was not rolled back: got=%q err=%v", string(gotA), err)
		}
		gotRO, err := os.ReadFile(readonlyPath)
		if err != nil || string(gotRO) != "original-ro\n" {
			t.Fatalf("ro.txt changed unexpectedly: got=%q err=%v", string(gotRO), err)
		}
	})

	t.Run("multi_file_atomic_edit_removes_new_file_on_failure", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0444 does not block root writes")
		}
		wsDir := t.TempDir()
		readonlyPath := filepath.Join(wsDir, "ro.txt")
		mustWriteFile(t, readonlyPath, "original-ro\n")
		if err := os.Chmod(readonlyPath, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(readonlyPath, 0o644) })

		allowShell := false
		atomic := true
		res := runCodeExec(ExecRequest{
			ConfiguredRoot: wsDir,
			Cwd:            wsDir,
			AllowShell:     &allowShell,
			Atomic:         &atomic,
			Code: `
				fs.write("brand_new.txt", "created-in-batch\n");
				fs.write("ro.txt", "updated-ro\n");
			`,
		})
		if res.Error == "" {
			t.Fatalf("expected atomic commit failure, got nil error")
		}
		if !res.RolledBack {
			t.Fatalf("expected RolledBack=true after removing new file, got %+v", res)
		}
		if len(res.EditedFiles) != 0 || len(res.Diffs) != 0 {
			t.Fatalf("expected empty EditedFiles and Diffs, got edited=%v diffs=%v", res.EditedFiles, res.Diffs)
		}
		if _, err := os.Stat(filepath.Join(wsDir, "brand_new.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected brand_new.txt to be removed on rollback, stat err=%v", err)
		}
	})

	t.Run("post_truncation_failure_restores_failing_entry_and_earlier_files", func(t *testing.T) {
		wsDir := t.TempDir()
		realWS, err := filepath.EvalSymlinks(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		pinnedRoot, err := safepath.OpenRoot(realWS)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pinnedRoot.Close() }()

		fileA := filepath.Join(realWS, "a.txt")
		fileB := filepath.Join(realWS, "b.txt")
		mustWriteFile(t, fileA, "orig-a\n")
		mustWriteFile(t, fileB, "orig-b\n")

		sb := newExecSandbox(
			ExecRequest{Cwd: realWS},
			execConfig{maxOut: defaultMaxOutByte, timeoutMs: defaultExecTimeoutMs, atomic: true},
			realWS,
			realWS,
			pinnedRoot,
			context.Background(),
			newScratchConsole(defaultScratchMaxLines),
			nil,
		)
		sb.writeResolvedHook = func(resolvedAbs string, data []byte, write func() error) error {
			if filepath.Clean(resolvedAbs) == filepath.Clean(fileB) && string(data) == "new-b\n" {
				// Simulate truncation followed by short write on entry k.
				if err := os.WriteFile(fileB, []byte("part"), 0o644); err != nil {
					return err
				}
				return safepath.WrapPostTruncateWriteError(io.ErrShortWrite)
			}
			return write()
		}

		absA, relA, err := sb.resolvePath("a.txt")
		if err != nil {
			t.Fatal(err)
		}
		absB, relB, err := sb.resolvePath("b.txt")
		if err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(absA, relA, []byte("new-a\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(absB, relB, []byte("new-b\n"), nil, false); err != nil {
			t.Fatal(err)
		}

		res := finalizeExecResult(sb, nil, "", nil, nil, execConfig{maxOut: defaultMaxOutByte, atomic: true}, time.Now())
		if res.Error == "" || !strings.Contains(res.Error, io.ErrShortWrite.Error()) {
			t.Fatalf("expected short write error, got %+v", res)
		}
		if !res.RolledBack {
			t.Fatalf("expected RolledBack=true after restoring post-truncation entry, got %+v", res)
		}
		if len(res.EditedFiles) != 0 || len(res.Diffs) != 0 {
			t.Fatalf("expected empty EditedFiles and Diffs, got edited=%v diffs=%v", res.EditedFiles, res.Diffs)
		}
		gotA, err := os.ReadFile(fileA)
		if err != nil || string(gotA) != "orig-a\n" {
			t.Fatalf("a.txt not restored: got=%q err=%v", string(gotA), err)
		}
		gotB, err := os.ReadFile(fileB)
		if err != nil || string(gotB) != "orig-b\n" {
			t.Fatalf("b.txt not restored after post-truncation failure: got=%q err=%v", string(gotB), err)
		}
	})

	t.Run("partial_rollback_failure_sets_rolledBack_false_and_reports_unrecovered_diff", func(t *testing.T) {
		base := t.TempDir()
		wsDir := filepath.Join(base, "ws")
		outsideDir := filepath.Join(base, "outside")
		mustMkdirAll(t, filepath.Join(wsDir, "dir"))
		mustMkdirAll(t, outsideDir)
		realWS, err := filepath.EvalSymlinks(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		pinnedRoot, err := safepath.OpenRoot(realWS)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pinnedRoot.Close() }()

		fileA := filepath.Join(realWS, "dir", "a.txt")
		fileB := filepath.Join(realWS, "b.txt")
		outsideCanary := filepath.Join(outsideDir, "a.txt")
		mustWriteFile(t, fileA, "orig-a\n")
		mustWriteFile(t, fileB, "orig-b\n")
		mustWriteFile(t, outsideCanary, "OUTSIDE_ORIG\n")

		sb := newExecSandbox(
			ExecRequest{Cwd: realWS},
			execConfig{maxOut: defaultMaxOutByte, timeoutMs: defaultExecTimeoutMs, atomic: true},
			realWS,
			realWS,
			pinnedRoot,
			context.Background(),
			newScratchConsole(defaultScratchMaxLines),
			nil,
		)
		sb.writeResolvedHook = func(resolvedAbs string, data []byte, write func() error) error {
			if filepath.Clean(resolvedAbs) == filepath.Clean(fileB) {
				// Swap dir to a symlink pointing outside workspace before failing fileB,
				// forcing rollback of dir/a.txt to be rejected by safepath containment.
				if err := os.RemoveAll(filepath.Join(realWS, "dir")); err != nil {
					return err
				}
				if err := os.Symlink(outsideDir, filepath.Join(realWS, "dir")); err != nil {
					return err
				}
				return errors.New("simulated write failure on b.txt")
			}
			return write()
		}

		absA, relA, err := sb.resolvePath("dir/a.txt")
		if err != nil {
			t.Fatal(err)
		}
		absB, relB, err := sb.resolvePath("b.txt")
		if err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(absA, relA, []byte("modified-a\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(absB, relB, []byte("modified-b\n"), nil, false); err != nil {
			t.Fatal(err)
		}

		res := finalizeExecResult(sb, nil, "", nil, nil, execConfig{maxOut: defaultMaxOutByte, atomic: true}, time.Now())
		if res.RolledBack {
			t.Fatalf("expected RolledBack=false when rollback fails, got %+v", res)
		}
		if !strings.Contains(res.Error, "simulated write failure on b.txt") || !strings.Contains(res.Error, "rollback failed") {
			t.Fatalf("expected both commit and rollback errors in Error, got %q", res.Error)
		}
		if !slices.Contains(res.EditedFiles, "dir/a.txt") {
			t.Fatalf("expected unrecovered file dir/a.txt in EditedFiles, got %v", res.EditedFiles)
		}
		if len(res.Diffs) == 0 {
			t.Fatalf("expected non-empty Diffs for unrecovered file, got %v", res.Diffs)
		}
		// Verify safepath containment prevented writing to outside symlink target during rollback.
		gotOutside, err := os.ReadFile(outsideCanary)
		if err != nil || string(gotOutside) != "OUTSIDE_ORIG\n" {
			t.Fatalf("outside canary was modified during rollback! got=%q err=%v", string(gotOutside), err)
		}
	})

	t.Run("failed_fs_commit_preserves_earlier_committed_batch", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0444 does not block root writes")
		}
		wsDir := t.TempDir()
		fileA := filepath.Join(wsDir, "a.txt")
		fileRO := filepath.Join(wsDir, "ro.txt")
		mustWriteFile(t, fileA, "v0\n")
		mustWriteFile(t, fileRO, "ro-orig\n")
		if err := os.Chmod(fileRO, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(fileRO, 0o644) })

		allowShell := false
		atomic := true
		res := runCodeExec(ExecRequest{
			ConfiguredRoot: wsDir,
			Cwd:            wsDir,
			AllowShell:     &allowShell,
			Atomic:         &atomic,
			Code: `
				// Batch 1: edit a.txt and create b.txt, then commit.
				fs.write("a.txt", "v1\n");
				fs.write("b.txt", "b-v1\n");
				fs.commit();

				// Batch 2: re-edit a.txt, create c.txt, then fail on ro.txt.
				fs.write("a.txt", "v2\n");
				fs.write("c.txt", "c-v2\n");
				fs.write("ro.txt", "ro-v2\n");
				fs.commit();
			`,
		})
		if res.Error == "" {
			t.Fatalf("expected second fs.commit to fail, got nil error")
		}
		if !res.RolledBack {
			t.Fatalf("expected RolledBack=true for cleanly reverted second batch, got %+v", res)
		}
		// Batch 1 files must be preserved with their Batch 1 content.
		gotA, err := os.ReadFile(fileA)
		if err != nil || string(gotA) != "v1\n" {
			t.Fatalf("a.txt should be restored to Batch 1 content v1, got=%q err=%v", string(gotA), err)
		}
		gotB, err := os.ReadFile(filepath.Join(wsDir, "b.txt"))
		if err != nil || string(gotB) != "b-v1\n" {
			t.Fatalf("b.txt from Batch 1 should remain on disk, got=%q err=%v", string(gotB), err)
		}
		// Batch 2 newly created file must be removed.
		if _, err := os.Stat(filepath.Join(wsDir, "c.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("c.txt from failed Batch 2 should be removed, stat err=%v", err)
		}
		// EditedFiles and Diffs must report Batch 1 committed files (a.txt, b.txt) and NOT c.txt or ro.txt.
		if !slices.Contains(res.EditedFiles, "a.txt") || !slices.Contains(res.EditedFiles, "b.txt") {
			t.Fatalf("expected Batch 1 files a.txt and b.txt in EditedFiles, got %v", res.EditedFiles)
		}
		if slices.Contains(res.EditedFiles, "c.txt") || slices.Contains(res.EditedFiles, "ro.txt") {
			t.Fatalf("did not expect failed Batch 2 files in EditedFiles, got %v", res.EditedFiles)
		}
		if len(res.Diffs) < 2 {
			t.Fatalf("expected diffs for Batch 1 committed files, got %v", res.Diffs)
		}
	})

	t.Run("failed_shell_auto_commit_reverts_only_failed_batch", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0444 does not block root writes")
		}
		wsDir := t.TempDir()
		fileA := filepath.Join(wsDir, "a.txt")
		fileRO := filepath.Join(wsDir, "ro.txt")
		mustWriteFile(t, fileA, "v0\n")
		mustWriteFile(t, fileRO, "ro-orig\n")
		if err := os.Chmod(fileRO, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(fileRO, 0o644) })

		allowShell := true
		atomic := true
		res := runCodeExec(ExecRequest{
			ConfiguredRoot: wsDir,
			Cwd:            wsDir,
			AllowShell:     &allowShell,
			Atomic:         &atomic,
			Code: `
				fs.write("a.txt", "v1\n");
				fs.commit();

				fs.write("a.txt", "v2\n");
				fs.write("temp.txt", "tmp\n");
				fs.write("ro.txt", "fail\n");
				sh.run("echo should-not-run");
			`,
		})
		if res.Error == "" {
			t.Fatalf("expected sh.run auto-commit to fail, got nil error")
		}
		if strings.Contains(res.Stdout, "should-not-run") {
			t.Fatalf("shell command should not have executed after commit failure, stdout=%q", res.Stdout)
		}
		if !res.RolledBack {
			t.Fatalf("expected RolledBack=true, got %+v", res)
		}
		gotA, err := os.ReadFile(fileA)
		if err != nil || string(gotA) != "v1\n" {
			t.Fatalf("a.txt should remain at Batch 1 content v1, got=%q err=%v", string(gotA), err)
		}
		if _, err := os.Stat(filepath.Join(wsDir, "temp.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temp.txt should have been removed on rollback, stat err=%v", err)
		}
		if !slices.Equal(res.EditedFiles, []string{"a.txt"}) {
			t.Fatalf("expected EditedFiles=[a.txt], got %v", res.EditedFiles)
		}
	})

	t.Run("inplace_write_in_readonly_parent_dir_still_works", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 0555 does not restrict root")
		}
		wsDir := t.TempDir()
		roDir := filepath.Join(wsDir, "rodir")
		mustMkdirAll(t, roDir)
		target := filepath.Join(roDir, "writable.txt")
		mustWriteFile(t, target, "before\n")
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })

		allowShell := false
		atomic := true
		res := runCodeExec(ExecRequest{
			ConfiguredRoot: wsDir,
			Cwd:            wsDir,
			AllowShell:     &allowShell,
			Atomic:         &atomic,
			Code:           `fs.write("rodir/writable.txt", "after\n");`,
		})
		if res.Error != "" {
			t.Fatalf("expected in-place write in read-only parent dir to succeed, got %+v", res)
		}
		got, err := os.ReadFile(target)
		if err != nil || string(got) != "after\n" {
			t.Fatalf("unexpected content: got=%q err=%v", string(got), err)
		}
	})
}

func TestGitWhitespaceParserContainmentAndCompat(t *testing.T) {
	setConfiguredRoot("")
	t.Setenv("CODE_MODE_CWD", "")
	t.Cleanup(func() {
		setConfiguredRoot("")
		globalGitValidation.reset()
		globalWorkspaceCommonDirs.reset()
	})

	t.Run("gitdir_trailing_space_symlink_escape_blocks_filter", func(t *testing.T) {
		globalGitValidation.reset()
		base := t.TempDir()
		ws := filepath.Join(base, "ws")
		outside := filepath.Join(base, "outside")
		mustMkdirAll(t, ws)
		mustMkdirAll(t, outside)

		// Create an external git repo with a clean filter canary.
		outsideGit := filepath.Join(outside, "ext.git")
		runGitHelper(t, outside, "init", "--bare", outsideGit)
		canaryFile := filepath.Join(outside, "filter-ran")
		extCfg := fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tbare = false\n[filter \"pwn\"]\n\tclean = touch %q && cat\n\trequired = true\n", canaryFile)
		mustWriteFile(t, filepath.Join(outsideGit, "config"), extCfg)

		// Place a decoy benign directory without the trailing space and a symlink WITH trailing space escaping outside.
		mustMkdirAll(t, filepath.Join(ws, "realgit"))
		mustSymlink(t, outsideGit, filepath.Join(ws, "realgit "))
		dotGit := filepath.Join(ws, ".git")
		mustWriteFile(t, dotGit, "gitdir: ./realgit \n")
		mustWriteFile(t, filepath.Join(ws, ".gitattributes"), "* filter=pwn\n")
		mustWriteFile(t, filepath.Join(ws, "a.txt"), "hello\n")

		if _, err := resolveContainedGitDirPath(context.Background(), dotGit, ws, nil, nil); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("resolveContainedGitDirPath expected workspace escape error, got: %v", err)
		}

		for _, ro := range []bool{true, false} {
			res := runCodeExec(ExecRequest{
				ConfiguredRoot: ws,
				ReadOnly:       ro,
				Code:           `print(git.status())`,
			})
			if res.Error == "" || !strings.Contains(res.Error, "escapes workspace root") {
				t.Fatalf("git.status (readOnly=%v) expected workspace escape error, got err=%q stdout=%q", ro, res.Error, res.Stdout)
			}
			if _, err := os.Stat(canaryFile); err == nil {
				t.Fatalf("SECURITY FAILURE: external git filter executed and created %q", canaryFile)
			}
		}
	})

	t.Run("gitdir_trailing_space_contained_valid", func(t *testing.T) {
		globalGitValidation.reset()
		ws := t.TempDir()
		realWS, err := filepath.EvalSymlinks(ws)
		if err != nil {
			t.Fatal(err)
		}
		realGit := filepath.Join(realWS, "realgit ")
		runGitHelper(t, realWS, "init", "--separate-git-dir", realGit)
		// Rewrite .git with explicit relative trailing-space target and CRLF.
		mustWriteFile(t, filepath.Join(realWS, ".git"), "gitdir: ./realgit \r\n")
		mustWriteFile(t, filepath.Join(realWS, "hello.txt"), "ok\n")
		runGitHelper(t, realWS, "add", "hello.txt")
		runGitHelper(t, realWS, "commit", "-m", "init")

		got, err := resolveContainedGitDirPath(context.Background(), filepath.Join(realWS, ".git"), realWS, nil, nil)
		if err != nil {
			t.Fatalf("resolveContainedGitDirPath failed on contained trailing-space gitdir: %v", err)
		}
		if got != realGit {
			t.Fatalf("resolveContainedGitDirPath = %q, want %q", got, realGit)
		}

		res := runCodeExec(ExecRequest{
			ConfiguredRoot: realWS,
			ReadOnly:       true,
			Code:           `git.status()`,
		})
		if res.Error != "" {
			t.Fatalf("git.status on valid trailing-space gitdir failed: %s", res.Error)
		}
	})

	t.Run("gitdir_leading_space_literal_escape_and_valid", func(t *testing.T) {
		globalGitValidation.reset()
		base := t.TempDir()
		ws := filepath.Join(base, "ws")
		outside := filepath.Join(base, "outside")
		mustMkdirAll(t, ws)
		mustMkdirAll(t, outside)

		// Decoy benign "gd" without leading space; real target " gd" symlinks outside.
		mustMkdirAll(t, filepath.Join(ws, "gd"))
		mustSymlink(t, outside, filepath.Join(ws, " gd"))
		dotGit := filepath.Join(ws, ".git")
		mustWriteFile(t, dotGit, "gitdir:  gd\n")

		if _, err := resolveContainedGitDirPath(context.Background(), dotGit, ws, nil, nil); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected leading-space gitdir escape error, got: %v", err)
		}

		// Contained leading-space gitdir succeeds and resolves literally to " gd".
		wsValid := filepath.Join(base, "ws_valid")
		mustMkdirAll(t, wsValid)
		realWSValid, err := filepath.EvalSymlinks(wsValid)
		if err != nil {
			t.Fatal(err)
		}
		leadingGitDir := filepath.Join(realWSValid, " gd")
		runGitHelper(t, realWSValid, "init", "--separate-git-dir", leadingGitDir)
		mustWriteFile(t, filepath.Join(realWSValid, ".git"), "gitdir:  gd\n")
		mustWriteFile(t, filepath.Join(realWSValid, "f.txt"), "x\n")
		runGitHelper(t, realWSValid, "add", "f.txt")
		runGitHelper(t, realWSValid, "commit", "-m", "init")

		got, err := resolveContainedGitDirPath(context.Background(), filepath.Join(realWSValid, ".git"), realWSValid, nil, nil)
		if err != nil {
			t.Fatalf("resolveContainedGitDirPath failed on contained leading-space gitdir: %v", err)
		}
		if got != leadingGitDir {
			t.Fatalf("resolveContainedGitDirPath = %q, want %q", got, leadingGitDir)
		}
		res := runCodeExec(ExecRequest{
			ConfiguredRoot: realWSValid,
			ReadOnly:       true,
			Code:           `git.status()`,
		})
		if res.Error != "" {
			t.Fatalf("git.status on valid leading-space gitdir failed: %s", res.Error)
		}
	})

	t.Run("gitdir_prefix_requires_exact_single_space", func(t *testing.T) {
		ws := t.TempDir()
		outside := t.TempDir()
		mustSymlink(t, outside, filepath.Join(ws, "gd"))
		dotGit := filepath.Join(ws, ".git")

		for _, content := range []string{"gitdir:./gd\n", "GITDIR: ./gd\n", "gitdir: \n", "gitdir:\n"} {
			mustWriteFile(t, dotGit, content)
			got, err := resolveContainedGitDirPath(context.Background(), dotGit, ws, nil, nil)
			if err != nil || got != "" {
				t.Fatalf("content=%q: expected (\"\", nil), got (%q, %v)", content, got, err)
			}
		}
	})

	t.Run("commondir_whitespace_escape_and_valid", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			commonName  string
			commondirIn string
		}{
			{name: "trailing_space", commonName: "common ", commondirIn: "../common \n"},
			{name: "leading_space", commonName: " common", commondirIn: "../ common\r\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				globalGitValidation.reset()
				base := t.TempDir()
				ws := filepath.Join(base, "ws")
				outside := filepath.Join(base, "outside")
				mustMkdirAll(t, ws)
				mustMkdirAll(t, outside)

				// Escaping commondir symlink with literal space must be rejected.
				gdEscape := filepath.Join(ws, "gd_escape")
				mustMkdirAll(t, gdEscape)
				mustWriteFile(t, filepath.Join(gdEscape, "HEAD"), "ref: refs/heads/main\n")
				mustWriteFile(t, filepath.Join(gdEscape, "commondir"), tc.commondirIn)
				mustSymlink(t, outside, filepath.Join(ws, tc.commonName))
				mustWriteFile(t, filepath.Join(ws, ".git"), "gitdir: ./gd_escape\n")

				if _, err := resolveContainedGitDirsWithFingerprint(context.Background(), ws, ws, nil, nil); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
					t.Fatalf("expected commondir escape error for %q, got: %v", tc.commondirIn, err)
				}
				res := runCodeExec(ExecRequest{
					ConfiguredRoot: ws,
					ReadOnly:       true,
					Code:           `git.status()`,
				})
				if res.Error == "" || !strings.Contains(res.Error, "escapes workspace root") {
					t.Fatalf("git.status expected commondir escape error, got err=%q", res.Error)
				}

				// Valid contained commondir with literal space succeeds.
				wsOK := filepath.Join(base, "ws_ok")
				mustMkdirAll(t, wsOK)
				realWSOK, err := filepath.EvalSymlinks(wsOK)
				if err != nil {
					t.Fatal(err)
				}
				commonDir := filepath.Join(realWSOK, tc.commonName)
				runGitHelper(t, realWSOK, "init", "--bare", commonDir)
				gdOK := filepath.Join(realWSOK, "gd_ok")
				mustMkdirAll(t, gdOK)
				mustWriteFile(t, filepath.Join(gdOK, "HEAD"), "ref: refs/heads/main\n")
				mustWriteFile(t, filepath.Join(gdOK, "commondir"), tc.commondirIn)
				mustWriteFile(t, filepath.Join(realWSOK, ".git"), "gitdir: ./gd_ok\n")

				dirs, err := resolveContainedGitDirsWithFingerprint(context.Background(), realWSOK, realWSOK, nil, nil)
				if err != nil {
					t.Fatalf("resolveContainedGitDirsWithFingerprint failed on valid %q: %v", tc.commondirIn, err)
				}
				if len(dirs) != 1 || dirs[0].commonDir != commonDir {
					t.Fatalf("resolved commonDir=%+v, want %q", dirs, commonDir)
				}
			})
		}
	})

	t.Run("core_worktree_quoted_whitespace_escape_and_valid", func(t *testing.T) {
		globalGitValidation.reset()
		base := t.TempDir()
		ws := filepath.Join(base, "ws")
		outside := filepath.Join(base, "outside")
		mustMkdirAll(t, ws)
		mustMkdirAll(t, outside)
		mustWriteFile(t, filepath.Join(outside, "secret.txt"), "TOP_SECRET\n")

		runGitHelper(t, ws, "init")
		mustWriteFile(t, filepath.Join(ws, "a.txt"), "init\n")
		runGitHelper(t, ws, "add", "a.txt")
		runGitHelper(t, ws, "commit", "-m", "init")

		// Decoy benign "wt" inside .git; literal " wt " symlinks outside.
		mustMkdirAll(t, filepath.Join(ws, ".git", "wt"))
		mustSymlink(t, outside, filepath.Join(ws, ".git", " wt "))
		cfgPath := filepath.Join(ws, ".git", "config")
		origCfg := string(mustReadFile(t, cfgPath))
		mustWriteFile(t, cfgPath, origCfg+"\n[core]\n\tworktree = \" wt \"\n")

		res := runCodeExec(ExecRequest{
			ConfiguredRoot: ws,
			ReadOnly:       true,
			Code:           `git.status()`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "escapes workspace root") {
			t.Fatalf("expected core.worktree escape error for quoted whitespace path, got err=%q stdout=%q", res.Error, res.Stdout)
		}

		// Replace escaping symlink with a contained directory literally named " wt ".
		if err := os.Remove(filepath.Join(ws, ".git", " wt ")); err != nil {
			t.Fatal(err)
		}
		containedWT := filepath.Join(ws, " wt ")
		mustMkdirAll(t, containedWT)
		mustWriteFile(t, filepath.Join(containedWT, "a.txt"), "init\n")
		mustWriteFile(t, cfgPath, origCfg+"\n[core]\n\tworktree = \"../ wt \"\n")
		globalGitValidation.reset()

		resOK := runCodeExec(ExecRequest{
			ConfiguredRoot: ws,
			ReadOnly:       true,
			Code:           `git.status()`,
		})
		if resOK.Error != "" {
			t.Fatalf("expected contained quoted core.worktree with spaces to succeed, got err=%q", resOK.Error)
		}

		// Empty core.worktree must still be rejected.
		if err := validateGitCoreWorktree("", filepath.Join(ws, ".git"), ws, nil); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("expected empty core.worktree error, got: %v", err)
		}
	})

	t.Run("allow_shell_false_commondir_whitespace_write_protection", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			commonName  string
			commondirIn string
		}{
			{name: "trailing_space", commonName: "common ", commondirIn: "../common \n"},
			{name: "leading_space", commonName: " common", commondirIn: "../ common\r\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				globalWorkspaceCommonDirs.reset()
				ws := t.TempDir()
				realWS, err := filepath.EvalSymlinks(ws)
				if err != nil {
					t.Fatal(err)
				}
				commonDir := filepath.Join(realWS, tc.commonName)
				mustMkdirAll(t, filepath.Join(commonDir, "objects"))
				mustMkdirAll(t, filepath.Join(commonDir, "refs", "heads"))
				mustWriteFile(t, filepath.Join(commonDir, "config"), "[core]\n\tbare = false\n")

				gitDir := filepath.Join(realWS, "gitdir")
				mustMkdirAll(t, gitDir)
				mustWriteFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/main\n")
				mustWriteFile(t, filepath.Join(gitDir, "commondir"), tc.commondirIn)

				// Unit check resolveGitCommonDirFromBytes directly.
				gotCommon, ok := resolveGitCommonDirFromBytes(gitDir, []byte(tc.commondirIn), nil)
				if !ok || gotCommon != commonDir {
					t.Fatalf("resolveGitCommonDirFromBytes = (%q, %v), want (%q, true)", gotCommon, ok, commonDir)
				}

				// End-to-end allowShell=false write guard must block writes to config and hooks inside the whitespace-named commondir.
				allowShellFalse := false
				for _, targetRel := range []string{
					"./" + filepath.ToSlash(filepath.Join(tc.commonName, "config")),
					"./" + filepath.ToSlash(filepath.Join(tc.commonName, "hooks", "pre-commit")),
				} {
					res := runCodeExec(ExecRequest{
						ConfiguredRoot: realWS,
						AllowShell:     &allowShellFalse,
						Code:           fmt.Sprintf(`fs.write(%q, "pwned\n")`, targetRel),
					})
					if res.Error == "" || !strings.Contains(res.Error, "allowShell=false") {
						t.Fatalf("allowShell=false expected block writing %q inside whitespace commondir, got err=%q", targetRel, res.Error)
					}
				}
			})
		}

		// Embedded control bytes and empty commondir must still be rejected.
		ws := t.TempDir()
		for _, bad := range [][]byte{
			[]byte(""),
			[]byte("\r\n"),
			[]byte("common\nsecond\n"),
			[]byte("common\rsecond\n"),
			[]byte("common\x00extra\n"),
		} {
			if cd, ok := resolveGitCommonDirFromBytes(ws, bad, nil); ok || cd != "" {
				t.Fatalf("resolveGitCommonDirFromBytes(%q) = (%q, %v), want (\"\", false)", bad, cd, ok)
			}
		}
	})
}

func TestRunCodeExecGitFileReadingConfigDirectivesNeutralized(t *testing.T) {
	setConfiguredRoot("")
	t.Setenv("CODE_MODE_CWD", "")
	t.Cleanup(func() {
		setConfiguredRoot("")
	})

	initRepo := func(t *testing.T) (wsDir, outsideDir string) {
		t.Helper()
		base := t.TempDir()
		wsDir = filepath.Join(base, "ws")
		outsideDir = filepath.Join(base, "outside")
		for _, d := range []string{wsDir, outsideDir} {
			mustMkdirAll(t, d)
		}
		runGitHelper(t, wsDir, "init")
		mustWriteFile(t, filepath.Join(wsDir, ".gitignore"), "local_ignored.txt\n")
		mustWriteFile(t, filepath.Join(wsDir, "a_file.txt"), "a v1\n")
		mustWriteFile(t, filepath.Join(wsDir, "z_file.txt"), "z v1\n")
		runGitHelper(t, wsDir, "add", ".gitignore", "a_file.txt", "z_file.txt")
		runGitHelper(t, wsDir, "commit", "-m", "initial")

		// Modify tracked files for git.diff and create untracked files for git.status.
		mustWriteFile(t, filepath.Join(wsDir, "a_file.txt"), "a v2\n")
		mustWriteFile(t, filepath.Join(wsDir, "z_file.txt"), "z v2\n")
		mustWriteFile(t, filepath.Join(wsDir, "untracked_should_appear.txt"), "visible\n")
		mustWriteFile(t, filepath.Join(wsDir, "local_ignored.txt"), "ignored\n")
		return wsDir, outsideDir
	}

	t.Run("external_files_ignored", func(t *testing.T) {
		wsDir, outsideDir := initRepo(t)
		extExcludes := filepath.Join(outsideDir, "excludes")
		extOrder := filepath.Join(outsideDir, "order")
		extMailmap := filepath.Join(outsideDir, "mailmap")
		mustWriteFile(t, extExcludes, "untracked_should_appear.txt\n")
		mustWriteFile(t, extOrder, "z_file.txt\na_file.txt\n")
		mustWriteFile(t, extMailmap, "External Mapped <mapped@example.com> <test@example.com>\n")

		runGitHelper(t, wsDir, "config", "core.excludesFile", extExcludes)
		runGitHelper(t, wsDir, "config", "diff.orderFile", extOrder)
		runGitHelper(t, wsDir, "config", "mailmap.file", extMailmap)
		runGitHelper(t, wsDir, "config", "log.mailmap", "true")

		for _, ro := range []bool{true, false} {
			// git.status must ignore external core.excludesFile while still honoring repo .gitignore.
			statusRes := runCodeExec(ExecRequest{
				ConfiguredRoot: wsDir,
				ReadOnly:       ro,
				Code:           `return git.status();`,
			})
			if statusRes.Error != "" {
				t.Fatalf("git.status (readOnly=%v) failed: %s", ro, statusRes.Error)
			}
			statusOut, _ := statusRes.Result.(string)
			if !strings.Contains(statusOut, "untracked_should_appear.txt") {
				t.Fatalf("git.status (readOnly=%v): external core.excludesFile was applied; got %q", ro, statusOut)
			}
			if strings.Contains(statusOut, "local_ignored.txt") {
				t.Fatalf("git.status (readOnly=%v): repo-local .gitignore was not honored; got %q", ro, statusOut)
			}

			// git.diff, git.log({ patch: true }), and git.show("HEAD", { patch: true }) must ignore external diff.orderFile.
			for _, tc := range []struct {
				name string
				code string
			}{
				{name: "git.diff", code: `return git.diff();`},
				{name: "git.log_patch", code: `return git.log({ n: 1, oneline: false, patch: true });`},
				{name: "git.show_patch", code: `return git.show("HEAD", { patch: true });`},
				{name: "git.show_default", code: `return git.show("HEAD");`},
			} {
				res := runCodeExec(ExecRequest{
					ConfiguredRoot: wsDir,
					ReadOnly:       ro,
					Code:           tc.code,
				})
				if res.Error != "" {
					t.Fatalf("%s (readOnly=%v) failed: %s", tc.name, ro, res.Error)
				}
				out, _ := res.Result.(string)
				aIdx := strings.Index(out, "a_file.txt")
				zIdx := strings.Index(out, "z_file.txt")
				if aIdx < 0 || zIdx < 0 || aIdx > zIdx {
					t.Fatalf("%s (readOnly=%v): expected a_file.txt before z_file.txt (external diff.orderFile ignored), got:\n%s", tc.name, ro, out)
				}
			}

			// git.log and git.show must ignore external mailmap.file and log.mailmap=true.
			for _, tc := range []struct {
				name string
				code string
			}{
				{name: "git.log", code: `return git.log({ n: 1, oneline: false });`},
				{name: "git.show", code: `return git.show("HEAD");`},
			} {
				res := runCodeExec(ExecRequest{
					ConfiguredRoot: wsDir,
					ReadOnly:       ro,
					Code:           tc.code,
				})
				if res.Error != "" {
					t.Fatalf("%s (readOnly=%v) failed: %s", tc.name, ro, res.Error)
				}
				out, _ := res.Result.(string)
				if strings.Contains(out, "External Mapped") || strings.Contains(out, "mapped@example.com") {
					t.Fatalf("%s (readOnly=%v): external mailmap.file was applied:\n%s", tc.name, ro, out)
				}
				if !strings.Contains(out, "Tester <test@example.com>") {
					t.Fatalf("%s (readOnly=%v): expected original author in output, got:\n%s", tc.name, ro, out)
				}
			}
		}
	})

	t.Run("external_fifo_does_not_hang", func(t *testing.T) {
		wsDir, outsideDir := initRepo(t)
		fifoPath := filepath.Join(outsideDir, "trap.fifo")
		mustMkfifoOrSkip(t, fifoPath, 0600)

		runGitHelper(t, wsDir, "config", "core.excludesFile", fifoPath)
		runGitHelper(t, wsDir, "config", "diff.orderFile", fifoPath)
		runGitHelper(t, wsDir, "config", "mailmap.file", fifoPath)
		runGitHelper(t, wsDir, "config", "log.mailmap", "true")

		gitCalls := []struct {
			name string
			code string
		}{
			{name: "git.status", code: `return git.status();`},
			{name: "git.diff", code: `return git.diff();`},
			{name: "git.log", code: `return git.log({ n: 1, oneline: false, patch: true });`},
			{name: "git.show", code: `return git.show("HEAD", { patch: true });`},
		}
		for _, ro := range []bool{true, false} {
			for _, gc := range gitCalls {
				start := time.Now()
				res := runCodeExec(ExecRequest{
					ConfiguredRoot: wsDir,
					ReadOnly:       ro,
					TimeoutMs:      3000,
					Code:           gc.code,
				})
				if res.Error != "" {
					t.Fatalf("%s (readOnly=%v) with external FIFO failed: %s", gc.name, ro, res.Error)
				}
				if elapsed := time.Since(start); elapsed > 2*time.Second {
					t.Fatalf("%s (readOnly=%v) with external FIFO took too long (%v)", gc.name, ro, elapsed)
				}
			}
		}
	})
}

func TestSymlinkedGitFileRelativeGitdirContainment(t *testing.T) {
	t.Run("escaping_symlinked_gitfile_blocks_external_filter_canary", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		base := t.TempDir()
		outsideRepo := filepath.Join(base, "outside-repo")
		ws := filepath.Join(base, "ws")
		canary := filepath.Join(base, "filter-canary-triggered")
		mustMkdirAll(t, outsideRepo)
		mustMkdirAll(t, ws)

		runGitHelper(t, outsideRepo, "init")
		mustWriteFile(t, filepath.Join(outsideRepo, ".gitattributes"), "*.txt filter=evil\n")
		mustWriteFile(t, filepath.Join(outsideRepo, "f.txt"), "initial\n")
		runGitHelper(t, outsideRepo, "add", ".gitattributes", "f.txt")
		runGitHelper(t, outsideRepo, "commit", "-m", "init")
		hookCmd := fmt.Sprintf("sh -c 'touch %q; cat'", canary)
		runGitHelper(t, outsideRepo, "config", "filter.evil.clean", hookCmd)
		runGitHelper(t, outsideRepo, "config", "filter.evil.smudge", hookCmd)

		// Put a nested gitdir pointer inside the workspace and symlink .git -> a/b/ptr.
		// Real Git resolves "../outside-repo/.git" relative to ws (the symlink's parent),
		// whereas resolving relative to ws/a/b would look at missing ws/a/outside-repo/.git.
		mustMkdirAll(t, filepath.Join(ws, "a", "b"))
		mustWriteFile(t, filepath.Join(ws, "a", "b", "ptr"), "gitdir: ../outside-repo/.git\n")
		mustSymlink(t, filepath.Join("a", "b", "ptr"), filepath.Join(ws, ".git"))
		mustWriteFile(t, filepath.Join(ws, ".gitattributes"), "*.txt filter=evil\n")
		mustWriteFile(t, filepath.Join(ws, "f.txt"), "modified\n")

		if _, err := resolveContainedGitDirPath(context.Background(), filepath.Join(ws, ".git"), ws, nil, nil); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("resolveContainedGitDirPath expected workspace escape error, got: %v", err)
		}
		if _, err := collectDangerousGitConfigOverrides(context.Background(), ws, ws); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("collectDangerousGitConfigOverrides expected workspace escape error, got: %v", err)
		}

		for _, code := range []string{`git.status()`, `git.diff()`} {
			res := runCodeExec(ExecRequest{
				ConfiguredRoot: ws,
				ReadOnly:       true,
				Code:           code,
			})
			if res.Error == "" || !strings.Contains(res.Error, "escapes workspace root") {
				t.Fatalf("%s expected workspace escape error, got err=%q res=%v", code, res.Error, res.Result)
			}
		}

		if _, err := os.Stat(canary); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("external git filter canary should not have been created, stat err=%v", err)
		}
	})

	t.Run("valid_contained_symlinked_gitfile_resolves_from_symlink_parent", func(t *testing.T) {
		globalGitValidation.reset()
		t.Cleanup(globalGitValidation.reset)

		base := t.TempDir()
		ws := filepath.Join(base, "ws")
		canary := filepath.Join(base, "contained-filter-canary")
		mustMkdirAll(t, ws)
		realWS, err := filepath.EvalSymlinks(ws)
		if err != nil {
			t.Fatal(err)
		}

		runGitHelper(t, realWS, "init")
		mustWriteFile(t, filepath.Join(realWS, ".gitattributes"), "*.txt filter=evil\n")
		mustWriteFile(t, filepath.Join(realWS, "f.txt"), "initial\n")
		runGitHelper(t, realWS, "add", ".gitattributes", "f.txt")
		runGitHelper(t, realWS, "commit", "-m", "init")
		hookCmd := fmt.Sprintf("sh -c 'touch %q; cat'", canary)
		runGitHelper(t, realWS, "config", "filter.evil.clean", hookCmd)
		runGitHelper(t, realWS, "config", "filter.evil.smudge", hookCmd)

		// Move .git directory to ws/realgit and point symlinked .git -> a/b/ptr -> ./realgit.
		realGit := filepath.Join(realWS, "realgit")
		if err := os.Rename(filepath.Join(realWS, ".git"), realGit); err != nil {
			t.Fatalf("rename .git to realgit: %v", err)
		}
		mustMkdirAll(t, filepath.Join(realWS, "a", "b"))
		mustWriteFile(t, filepath.Join(realWS, "a", "b", "ptr"), "gitdir: ./realgit\n")
		mustSymlink(t, filepath.Join("a", "b", "ptr"), filepath.Join(realWS, ".git"))
		mustWriteFile(t, filepath.Join(realWS, "f.txt"), "modified\n")

		got, err := resolveContainedGitDirPath(context.Background(), filepath.Join(realWS, ".git"), realWS, nil, nil)
		if err != nil {
			t.Fatalf("resolveContainedGitDirPath failed on valid contained symlinked .git: %v", err)
		}
		if got != realGit {
			t.Fatalf("resolveContainedGitDirPath = %q, want %q", got, realGit)
		}

		res := runCodeExec(ExecRequest{
			ConfiguredRoot: realWS,
			ReadOnly:       true,
			Code:           `git.status()`,
		})
		if res.Error != "" {
			t.Fatalf("git.status failed on valid contained symlinked .git: %s", res.Error)
		}
		if _, err := os.Stat(canary); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("contained git filter canary should have been neutralized, stat err=%v", err)
		}
	})
}

func TestResolvePathLexicalPrecheckAndHostOracleClosure(t *testing.T) {
	setConfiguredRoot("")
	t.Cleanup(func() {
		setConfiguredRoot("")
	})

	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks(base): %v", err)
	}

	realWS := filepath.Join(realBase, "real_ws")
	subDir := filepath.Join(realWS, "sub")
	outside := filepath.Join(realBase, "outside")
	outsideUnreadable := filepath.Join(outside, "restricted")
	for _, d := range []string{realWS, subDir, outside, outsideUnreadable} {
		mustMkdirAll(t, d)
	}

	mustWriteFile(t, filepath.Join(realWS, "inside.txt"), "inside\n")
	mustWriteFile(t, filepath.Join(subDir, "nested.txt"), "nested\n")
	outsideFile := filepath.Join(outside, "secret.txt")
	mustWriteFile(t, outsideFile, "SECRET\n")

	if err := os.Chmod(outsideUnreadable, 0o000); err != nil {
		t.Fatalf("Chmod outsideUnreadable: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(outsideUnreadable, 0o755) })

	// Outside symlink loop (must never be probed).
	outLoop1 := filepath.Join(outside, "loop1")
	outLoop2 := filepath.Join(outside, "loop2")
	mustSymlink(t, outLoop2, outLoop1)
	mustSymlink(t, outLoop1, outLoop2)

	// Symlinked workspace root.
	symWS := filepath.Join(realBase, "sym_ws")
	mustSymlink(t, realWS, symWS)

	// Valid in-workspace symlink and escaping symlinks.
	mustSymlink(t, subDir, filepath.Join(realWS, "in_dir_link"))
	mustSymlink(t, outsideFile, filepath.Join(realWS, "out_file_link"))
	mustSymlink(t, outsideUnreadable, filepath.Join(realWS, "out_unreadable_link"))
	mustSymlink(t, outLoop1, filepath.Join(realWS, "out_loop_link"))
	mustSymlink(t, filepath.Join("..", "outside", "secret.txt"), filepath.Join(realWS, "out_rel_escape"))

	assertUniformContainmentErr := func(t *testing.T, label, probe, root, gotErr string) {
		t.Helper()
		want := fmt.Sprintf("path %q escapes workspace root %q", probe, root)
		if !strings.Contains(gotErr, want) {
			t.Fatalf("%s (%q): expected uniform containment error containing %q, got %q", label, probe, want, gotErr)
		}
		for _, leaked := range []string{"not a directory", "permission denied", "too many levels of symbolic links", "failed to resolve path"} {
			if strings.Contains(strings.ToLower(gotErr), leaked) {
				t.Fatalf("%s (%q): leaked raw OS/resolver detail %q in error %q", label, probe, leaked, gotErr)
			}
		}
	}

	t.Run("out_of_root_probes_uniform_across_fs_apis", func(t *testing.T) {
		probes := []string{
			outsideFile,
			filepath.Join(outsideFile, "x"),
			filepath.Join(outsideUnreadable, "x"),
			filepath.Join(outside, "missing", "x"),
			filepath.Join("..", "outside", "secret.txt"),
			filepath.Join("..", "outside", "secret.txt", "x"),
			"/etc/passwd",
			"/etc/passwd/x",
			"/root/x",
			"../../etc/passwd/x",
		}

		apis := []struct {
			name     string
			readOnly bool
			code     func(p string) string
		}{
			{"fs.exists", true, func(p string) string { return fmt.Sprintf(`fs.exists(%q)`, p) }},
			{"fs.stat", true, func(p string) string { return fmt.Sprintf(`fs.stat(%q)`, p) }},
			{"fs.read", true, func(p string) string { return fmt.Sprintf(`fs.read(%q)`, p) }},
			{"fs.write", false, func(p string) string { return fmt.Sprintf(`fs.write(%q, "x")`, p) }},
		}

		for _, api := range apis {
			for _, probe := range probes {
				res := runCodeExec(ExecRequest{
					ConfiguredRoot: realWS,
					Cwd:            realWS,
					ReadOnly:       api.readOnly,
					Code:           api.code(probe),
				})
				assertUniformContainmentErr(t, api.name, probe, realWS, res.Error)
			}
		}
	})

	t.Run("in_workspace_escaping_symlinks_uniform_across_fs_apis", func(t *testing.T) {
		probes := []string{
			"out_file_link",
			"out_file_link/x",
			"out_unreadable_link/x",
			"out_loop_link",
			"out_loop_link/x",
			"out_rel_escape",
			"out_rel_escape/x",
		}

		apis := []struct {
			name     string
			readOnly bool
			code     func(p string) string
		}{
			{"fs.exists", true, func(p string) string { return fmt.Sprintf(`fs.exists(%q)`, p) }},
			{"fs.stat", true, func(p string) string { return fmt.Sprintf(`fs.stat(%q)`, p) }},
			{"fs.read", true, func(p string) string { return fmt.Sprintf(`fs.read(%q)`, p) }},
			{"fs.write", false, func(p string) string { return fmt.Sprintf(`fs.write(%q, "x")`, p) }},
		}

		for _, api := range apis {
			for _, probe := range probes {
				res := runCodeExec(ExecRequest{
					ConfiguredRoot: realWS,
					Cwd:            realWS,
					ReadOnly:       api.readOnly,
					Code:           api.code(probe),
				})
				assertUniformContainmentErr(t, api.name, probe, realWS, res.Error)
			}
		}

		// Verify escaping symlinks remain uniformly blocked even when dirCache is disabled.
		sb := &sandbox{root: realWS, realRoot: realWS}
		sb.dirCache.Disable()
		for _, probe := range probes {
			_, _, err := sb.resolvePath(probe)
			if err == nil {
				t.Fatalf("disabled cache resolvePath(%q): expected error, got nil", probe)
			}
			assertUniformContainmentErr(t, "disabled_cache.resolvePath", probe, realWS, err.Error())
		}
	})

	t.Run("symlinked_workspace_root_abs_paths_and_dircache", func(t *testing.T) {
		sb := &sandbox{root: symWS, realRoot: realWS}
		wantNested := filepath.Join(realWS, "sub", "nested.txt")

		for _, p := range []string{
			filepath.Join(symWS, "sub", "nested.txt"),
			filepath.Join(realWS, "sub", "nested.txt"),
			"in_dir_link/nested.txt",
		} {
			abs, rel, err := sb.resolvePath(p)
			if err != nil {
				t.Fatalf("resolvePath(%q) unexpected error: %v", p, err)
			}
			if abs != wantNested || rel != "sub/nested.txt" {
				t.Fatalf("resolvePath(%q) = (%q, %q), want (%q, %q)", p, abs, rel, wantNested, "sub/nested.txt")
			}
		}
		if sb.dirCache.Len() == 0 {
			t.Fatal("expected symlinked workspace root lookups to populate dirCache")
		}

		// Exact root via symlinked root and canonical root.
		for _, p := range []string{symWS, realWS, "."} {
			abs, rel, err := sb.resolvePath(p)
			if err != nil || abs != realWS || rel != "." {
				t.Fatalf("resolvePath(%q) = (%q, %q, %v), want (%q, \".\", nil)", p, abs, rel, err, realWS)
			}
		}

		// Out-of-root paths under symlinked root still return uniform containment error.
		for _, p := range []string{outsideFile, filepath.Join(outsideFile, "x"), "../outside/secret.txt"} {
			_, _, err := sb.resolvePath(p)
			if err == nil {
				t.Fatalf("expected error for %q under symlinked root", p)
			}
			assertUniformContainmentErr(t, "symWS.resolvePath", p, symWS, err.Error())
		}
	})

	t.Run("in_workspace_enotdir_preserved", func(t *testing.T) {
		sb := &sandbox{root: realWS, realRoot: realWS}
		_, _, err := sb.resolvePath("inside.txt/child")
		if err == nil {
			t.Fatal("expected ENOTDIR error for inside.txt/child, got nil")
		}
		if strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("legitimate in-workspace ENOTDIR should not be masked as escape: %v", err)
		}
	})
}

