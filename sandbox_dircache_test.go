package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSandboxDirCacheInvalidationOnShellAndRevert(t *testing.T) {
	setupWorkspace := func(t *testing.T) (ws, outside string) {
		t.Helper()
		base := t.TempDir()
		realBase, err := filepath.EvalSymlinks(base)
		if err != nil {
			t.Fatalf("EvalSymlinks: %v", err)
		}
		ws = filepath.Join(realBase, "ws")
		outside = filepath.Join(realBase, "outside")
		if err := os.MkdirAll(filepath.Join(ws, "sub"), 0o755); err != nil {
			t.Fatalf("MkdirAll ws: %v", err)
		}
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatalf("MkdirAll outside: %v", err)
		}
		if err := os.WriteFile(filepath.Join(ws, "sub", "data.txt"), []byte("inside\n"), 0o644); err != nil {
			t.Fatalf("WriteFile inside: %v", err)
		}
		if err := os.WriteFile(filepath.Join(outside, "data.txt"), []byte("SECRET\n"), 0o644); err != nil {
			t.Fatalf("WriteFile outside: %v", err)
		}
		return ws, outside
	}

	swapCmd := func(outside string) string {
		return fmt.Sprintf("rm -rf sub && ln -s %q sub", outside)
	}

	cases := []struct {
		name string
		code func(outside string) string
	}{
		{
			name: "sh.run invalidates cache",
			code: func(outside string) string {
				return fmt.Sprintf(`
const before = fs.read("sub/data.txt");
sh.run(%q);
fs.read("sub/data.txt");
`, swapCmd(outside))
			},
		},
		{
			name: "sh.parallel invalidates cache",
			code: func(outside string) string {
				return fmt.Sprintf(`
const before = fs.read("sub/data.txt");
sh.parallel([%q]);
fs.read("sub/data.txt");
`, swapCmd(outside))
			},
		},
		{
			name: "sh.checkAll invalidates cache",
			code: func(outside string) string {
				return fmt.Sprintf(`
const before = fs.read("sub/data.txt");
sh.checkAll([%q]);
fs.read("sub/data.txt");
`, swapCmd(outside))
			},
		},
		{
			name: "sh.spawn and sh.wait disable and invalidate cache",
			code: func(outside string) string {
				return fmt.Sprintf(`
const before = fs.read("sub/data.txt");
const j = sh.spawn(%q);
sh.wait(j.jobId, 5000);
fs.read("sub/data.txt");
`, swapCmd(outside))
			},
		},
		{
			name: "sh.kill invalidates cache",
			code: func(outside string) string {
				return fmt.Sprintf(`
const before = fs.read("sub/data.txt");
const j = sh.spawn(%q + " && touch .swapped && sleep 10");
for (let i = 0; i < 60 && !fs.exists(".swapped"); i++) {
  sh.wait(j.jobId, 50);
}
sh.kill(j.jobId);
fs.read("sub/data.txt");
`, swapCmd(outside))
			},
		},
		{
			name: "detached sh.run disables cache",
			code: func(outside string) string {
				return fmt.Sprintf(`
const before = fs.read("sub/data.txt");
const r = sh.run(%q + " && touch .swapped && sleep 5", { detachAfterMs: 50 });
if (r.detached) {
  for (let i = 0; i < 60 && !fs.exists(".swapped"); i++) {
    sh.wait(r.jobId, 50);
  }
  try { fs.read("sub/data.txt"); } catch (e) { sh.kill(r.jobId); throw e; }
  sh.kill(r.jobId);
}
fs.read("sub/data.txt");
`, swapCmd(outside))
			},
		},
	}

	allowShell := true
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws, outside := setupWorkspace(t)
			res := runCodeExec(ExecRequest{
				Code:       tc.code(outside),
				Cwd:        ws,
				AllowShell: &allowShell,
				TimeoutMs:  10000,
			})
			if res.Error == "" {
				t.Fatalf("expected symlink escape error after %s, got nil (stdout=%q)", tc.name, res.Stdout)
			}
			if !strings.Contains(res.Error, "escapes workspace root") {
				t.Fatalf("expected 'escapes workspace root' error, got: %s", res.Error)
			}
		})
	}
}

func TestSandboxDirCacheInvalidationOnRevert(t *testing.T) {
	ws := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	sb := &sandbox{
		root:            realWS,
		realRoot:        realWS,
		configuredRoot:  realWS,
		atomic:          false,
		allowShell:      false,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		committedData:   make(map[string][]byte),
		staged:          make(map[string][]byte),
		netDiffCache:    make(map[string]cachedNetDiff),
	}

	abs, rel, err := sb.resolvePath("nested/dir/new.txt")
	if err != nil {
		t.Fatalf("resolvePath: %v", err)
	}
	if err := sb.stageWriteResolved(abs, rel, []byte("hello\n"), nil, false); err != nil {
		t.Fatalf("stageWriteResolved: %v", err)
	}
	// Warm dirCache for nested/dir.
	if _, _, err := sb.resolvePath("nested/dir/new.txt"); err != nil {
		t.Fatalf("resolvePath warm: %v", err)
	}
	if sb.dirCache.Len() == 0 {
		t.Fatal("expected dirCache to be populated before revertAll")
	}

	if _, err := sb.revertAll(); err != nil {
		t.Fatalf("revertAll: %v", err)
	}
	if sb.dirCache.Len() != 0 {
		t.Fatalf("expected dirCache to be cleared after revertAll, got len=%d", sb.dirCache.Len())
	}
}

func TestSandboxReadSmartConcurrentDirCacheRace(t *testing.T) {
	ws := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	var paths []string
	for d := range 4 {
		dir := filepath.Join(realWS, fmt.Sprintf("pkg%d", d), "sub", "deep")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		for f := range 4 {
			name := fmt.Sprintf("file_%d.go", f)
			full := filepath.Join(dir, name)
			content := fmt.Sprintf("package deep\n\nfunc Fn_%d_%d() int { return %d }\n", d, f, d*10+f)
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			paths = append(paths, fmt.Sprintf("pkg%d/sub/deep/%s", d, name))
		}
	}

	// Build JS array literal of 16 nested files (>4 triggers parallel readSmartFiles workers).
	quoted := make([]string, len(paths))
	for i, p := range paths {
		quoted[i] = fmt.Sprintf("%q", p)
	}
	code := fmt.Sprintf(`return fs.readSmart([%s], { maxBytes: 64000 });`, strings.Join(quoted, ", "))

	res := runCodeExec(ExecRequest{
		Code:      code,
		Cwd:       realWS,
		ReadOnly:  true,
		TimeoutMs: 10000,
	})
	if res.Error != "" {
		t.Fatalf("fs.readSmart error: %s", res.Error)
	}
	out, ok := res.Result.(string)
	if !ok {
		t.Fatalf("expected string result, got %T", res.Result)
	}
	for d := range 4 {
		for f := range 4 {
			want := fmt.Sprintf("func Fn_%d_%d()", d, f)
			if !strings.Contains(out, want) {
				t.Errorf("readSmart output missing %q", want)
			}
		}
	}
}

func TestSandboxNonAtomicWriteSingleResolution(t *testing.T) {
	const fileCount = 50
	realRoot, relPaths := setupDepthTree(t, 8, fileCount)

	var resolveCalls atomic.Int64
	sb := &sandbox{
		root:            realRoot,
		realRoot:        realRoot,
		configuredRoot:  realRoot,
		atomic:          false,
		allowShell:      false,
		originals:       make(map[string]origFileSnap, fileCount),
		absByRel:        make(map[string]string, fileCount),
		committedOnDisk: make(map[string]bool, fileCount),
		committedData:   make(map[string][]byte, fileCount),
		staged:          make(map[string][]byte),
		netDiffCache:    make(map[string]cachedNetDiff),
		resolveHook: func() {
			resolveCalls.Add(1)
		},
	}

	// Existing parent directory: each non-atomic write should resolve exactly once.
	for i, rel := range relPaths {
		abs, cleanRel, err := sb.resolvePath(rel)
		if err != nil {
			t.Fatalf("resolvePath(%q): %v", rel, err)
		}
		if err := sb.checkWriteAllowed(abs, cleanRel); err != nil {
			t.Fatalf("checkWriteAllowed(%q): %v", rel, err)
		}
		payload := fmt.Appendf(nil, "updated %d\n", i)
		if err := sb.stageWriteResolved(abs, cleanRel, payload, nil, false); err != nil {
			t.Fatalf("stageWriteResolved(%q): %v", rel, err)
		}
	}
	if got := resolveCalls.Load(); got != fileCount {
		t.Fatalf("existing-dir non-atomic writes invoked resolvePath %d times for %d writes, want %d (1 per write)", got, fileCount, fileCount)
	}

	// Missing parent directory: dirfd-pinned WriteRegularFile creates missing
	// parents safely relative to the pinned root without needing a second
	// resolvePath call = 1 total.
	resolveCalls.Store(0)
	newRel := "brand/new/nested/file.txt"
	abs, cleanRel, err := sb.resolvePath(newRel)
	if err != nil {
		t.Fatalf("resolvePath(%q): %v", newRel, err)
	}
	if err := sb.stageWriteResolved(abs, cleanRel, []byte("created\n"), nil, false); err != nil {
		t.Fatalf("stageWriteResolved(%q): %v", newRel, err)
	}
	if got := resolveCalls.Load(); got != 1 {
		t.Fatalf("missing-dir non-atomic write invoked resolvePath %d times, want 1", got)
	}
	data, err := os.ReadFile(filepath.Join(realRoot, filepath.FromSlash(newRel)))
	if err != nil || string(data) != "created\n" {
		t.Fatalf("unexpected created file content: %q, err=%v", string(data), err)
	}
}

func TestNewExecSandboxReadOnlySkipsWriteMapsAndSeedsRoot(t *testing.T) {
	ws := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	if err := os.WriteFile(filepath.Join(realWS, "sample.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	roReq := ExecRequest{Code: `fs.read("sample.txt")`, Cwd: realWS, ReadOnly: true}
	roCfg, early := prepareExecConfig(roReq)
	if early != nil {
		t.Fatalf("prepareExecConfig(ro) unexpected error: %+v", early)
	}
	roSB := newExecSandbox(roReq, roCfg, realWS, realWS, nil, context.Background(), newScratchConsole(defaultScratchMaxLines), nil)
	if roSB.originals != nil || roSB.absByRel != nil || roSB.committedOnDisk != nil ||
		roSB.committedData != nil || roSB.staged != nil || roSB.netDiffCache != nil {
		t.Fatalf("expected all six write-tracking maps to be nil in ReadOnly sandbox")
	}
	if got := roSB.dirCache.SeededRoot(); got != realWS {
		t.Fatalf("expected ReadOnly dirCache.SeededRoot() = %q, got %q", realWS, got)
	}

	// Root-level resolvePath and read-only finalize helpers must work without allocating dirCache entries or panicking.
	abs, rel, err := roSB.resolvePath("sample.txt")
	if err != nil {
		t.Fatalf("roSB.resolvePath(sample.txt): %v", err)
	}
	if abs != filepath.Join(realWS, "sample.txt") || rel != "sample.txt" {
		t.Fatalf("unexpected resolvePath result: abs=%q rel=%q", abs, rel)
	}
	if roSB.dirCache.Len() != 0 {
		t.Fatalf("expected root-level read not to allocate dirCache entries map, got len=%d", roSB.dirCache.Len())
	}
	if err := roSB.commitStaged(); err != nil {
		t.Fatalf("roSB.commitStaged(): %v", err)
	}
	if edited, diffs := roSB.computeNetDiffs(false); len(edited) != 0 || len(diffs) != 0 {
		t.Fatalf("expected empty diffs in ReadOnly sandbox, got edited=%v diffs=%v", edited, diffs)
	}

	rwReq := ExecRequest{Code: `fs.read("sample.txt")`, Cwd: realWS, ReadOnly: false}
	rwCfg, early := prepareExecConfig(rwReq)
	if early != nil {
		t.Fatalf("prepareExecConfig(rw) unexpected error: %+v", early)
	}
	rwSB := newExecSandbox(rwReq, rwCfg, realWS, realWS, nil, context.Background(), newScratchConsole(defaultScratchMaxLines), nil)
	if rwSB.originals == nil || rwSB.absByRel == nil || rwSB.committedOnDisk == nil ||
		rwSB.committedData == nil || rwSB.staged == nil || rwSB.netDiffCache == nil {
		t.Fatalf("expected all six write-tracking maps to be allocated in writable sandbox")
	}
	if got := rwSB.dirCache.SeededRoot(); got != realWS {
		t.Fatalf("expected writable dirCache.SeededRoot() = %q, got %q", realWS, got)
	}
}

func TestResolveExecWorkspaceRootDeduplicatesConfiguredRoot(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	ws := filepath.Join(realBase, "ws")
	sub := filepath.Join(ws, "sub")
	outside := filepath.Join(realBase, "outside")
	for _, d := range []string{ws, sub, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", d, err)
		}
	}

	prevRoot := getConfiguredRoot()
	setConfiguredRoot("")
	t.Cleanup(func() { setConfiguredRoot(prevRoot) })

	var calls atomic.Int64
	prevHook := resolveCanonicalDirHook
	resolveCanonicalDirHook = func(string) { calls.Add(1) }
	t.Cleanup(func() { resolveCanonicalDirHook = prevHook })

	dedupCases := []struct {
		name      string
		req       ExecRequest
		stickyCwd string
	}{
		{
			name: "empty cwd defaults to configuredRoot",
			req:  ExecRequest{ConfiguredRoot: ws},
		},
		{
			name: "dot cwd joins to configuredRoot",
			req:  ExecRequest{ConfiguredRoot: ws, Cwd: "."},
		},
		{
			name:      "stickyCwd equals configuredRoot",
			req:       ExecRequest{ConfiguredRoot: ws},
			stickyCwd: ws,
		},
		{
			name: "explicit cwd equals configuredRoot",
			req:  ExecRequest{ConfiguredRoot: ws, Cwd: ws},
		},
		{
			name: "FallbackCwd equals configuredRoot",
			req:  ExecRequest{ConfiguredRoot: ws, FallbackCwd: ws},
		},
	}

	for _, tc := range dedupCases {
		t.Run(tc.name, func(t *testing.T) {
			calls.Store(0)
			absRoot, cfgRoot, err := resolveExecWorkspaceRoot(tc.req, tc.stickyCwd)
			if err != nil {
				t.Fatalf("resolveExecWorkspaceRoot: %v", err)
			}
			if absRoot != ws || cfgRoot != ws {
				t.Fatalf("got (%q, %q), want (%q, %q)", absRoot, cfgRoot, ws, ws)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("resolveCanonicalDir called %d times, want 1", got)
			}
		})
	}

	// Subdirectory under configuredRoot still canonicalizes both root and subdir.
	calls.Store(0)
	absRoot, cfgRoot, err := resolveExecWorkspaceRoot(ExecRequest{ConfiguredRoot: ws, Cwd: "sub"}, "")
	if err != nil {
		t.Fatalf("resolveExecWorkspaceRoot(sub): %v", err)
	}
	if absRoot != sub || cfgRoot != ws {
		t.Fatalf("got (%q, %q), want (%q, %q)", absRoot, cfgRoot, sub, ws)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("resolveCanonicalDir for subdir called %d times, want 2", got)
	}

	// Escape outside configuredRoot still fails closed.
	if _, _, err := resolveExecWorkspaceRoot(ExecRequest{ConfiguredRoot: ws, Cwd: outside}, ""); err == nil || !strings.Contains(err.Error(), "escapes configured workspace root") {
		t.Fatalf("expected escape error, got: %v", err)
	}
}

func TestPersistentSessionCodeReadDetectsInterTurnSymlinkSwap(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	ws := filepath.Join(realBase, "ws")
	sub := filepath.Join(ws, "sub")
	outside := filepath.Join(realBase, "outside")
	for _, d := range []string{sub, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(sub, "data.txt"), []byte("inside\n"), 0o644); err != nil {
		t.Fatalf("WriteFile inside: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "data.txt"), []byte("SECRET\n"), 0o644); err != nil {
		t.Fatalf("WriteFile outside: %v", err)
	}

	sid := "test-inter-turn-symlink-swap"
	r1 := runCodeExec(ExecRequest{
		Cwd:          ws,
		ReadOnly:     true,
		SessionId:    sid,
		ResetSession: true,
		Code:         `fs.read("sub/data.txt")`,
	})
	if r1.Error != "" {
		t.Fatalf("turn 1 unexpected error: %s", r1.Error)
	}
	if got, _ := r1.Result.(string); got != "inside\n" {
		t.Fatalf("turn 1 got %q, want %q", got, "inside\n")
	}

	// Externally replace sub with a symlink pointing outside the workspace between turns.
	if err := os.RemoveAll(sub); err != nil {
		t.Fatalf("RemoveAll(sub): %v", err)
	}
	if err := os.Symlink(outside, sub); err != nil {
		t.Fatalf("Symlink(outside, sub): %v", err)
	}

	r2 := runCodeExec(ExecRequest{
		Cwd:       ws,
		ReadOnly:  true,
		SessionId: sid,
		Code:      `fs.read("sub/data.txt")`,
	})
	if r2.Error == "" {
		t.Fatalf("turn 2 expected symlink escape error, got nil (result=%v)", r2.Result)
	}
	if !strings.Contains(r2.Error, "escapes workspace root") {
		t.Fatalf("turn 2 expected 'escapes workspace root' error, got: %s", r2.Error)
	}
}
