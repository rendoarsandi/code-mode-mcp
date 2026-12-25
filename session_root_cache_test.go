package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"code-mode-mcp/internal/safepath"
)

func getSessionPinnedRootForTest(pool *sessionPool, sid string, readOnly bool) *safepath.Root {
	pool.mu.Lock()
	sess := pool.sessions[sessionPoolKey(sid, readOnly)]
	pool.mu.Unlock()
	if sess == nil {
		return nil
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.pinnedRoot
}

func assertPinnedRootClosed(t *testing.T, label string, root *safepath.Root, probePath string) {
	t.Helper()
	if root == nil {
		t.Fatalf("%s: expected non-nil captured *safepath.Root", label)
	}
	if root.VerifyIdentity() {
		t.Fatalf("%s: expected closed *safepath.Root VerifyIdentity() == false", label)
	}
	if runtime.GOOS == "linux" {
		if _, err := root.Lstat(probePath); err == nil || !strings.Contains(err.Error(), "closed") {
			t.Fatalf("%s: expected closed root fd error on Lstat, got %v", label, err)
		}
	}
}

func TestPersistentSessionReusesPinnedRootAndSkipsCanonicalDir(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	ws := filepath.Join(realBase, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	mustWriteFile(t, filepath.Join(ws, "sample.txt"), "hello persistent session\n")

	prevRoot := getConfiguredRoot()
	setConfiguredRoot("")
	t.Cleanup(func() { setConfiguredRoot(prevRoot) })
	t.Setenv("CODE_MODE_CWD", "")

	var calls atomic.Int64
	prevHook := resolveCanonicalDirHook
	resolveCanonicalDirHook = func(string) { calls.Add(1) }
	t.Cleanup(func() { resolveCanonicalDirHook = prevHook })

	sid := "test-reuse-pinned-root"
	t.Cleanup(func() {
		_ = runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, SessionId: sid, ResetSession: true, Code: `1`})
	})

	// Turn 1 (warmup): resolves canonical dir and opens pinnedRoot.
	r1 := runCodeExec(ExecRequest{
		Cwd:          ws,
		ReadOnly:     true,
		SessionId:    sid,
		ResetSession: true,
		Code:         `fs.read("sample.txt")`,
	})
	if r1.Error != "" {
		t.Fatalf("turn 1 error: %s", r1.Error)
	}
	if calls.Load() == 0 {
		t.Fatalf("expected turn 1 warmup to call resolveCanonicalDir")
	}
	firstPinned := getSessionPinnedRootForTest(globalSessionPool, sid, true)
	if firstPinned == nil {
		t.Fatalf("expected session pinnedRoot to be cached after turn 1")
	}

	// Turn 2 with explicit canonical Cwd: zero resolveCanonicalDir calls and same *safepath.Root handle.
	calls.Store(0)
	r2 := runCodeExec(ExecRequest{
		Cwd:       ws,
		ReadOnly:  true,
		SessionId: sid,
		Code:      `fs.read("sample.txt")`,
	})
	if r2.Error != "" {
		t.Fatalf("turn 2 error: %s", r2.Error)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("turn 2 called resolveCanonicalDir %d times, want 0", got)
	}
	if secondPinned := getSessionPinnedRootForTest(globalSessionPool, sid, true); secondPinned != firstPinned {
		t.Fatalf("turn 2 did not reuse pinnedRoot handle")
	}

	// Turn 3 with empty Cwd (sticky): zero resolveCanonicalDir calls and same *safepath.Root handle.
	calls.Store(0)
	r3 := runCodeExec(ExecRequest{
		ReadOnly:  true,
		SessionId: sid,
		Code:      `fs.read("sample.txt")`,
	})
	if r3.Error != "" {
		t.Fatalf("turn 3 error: %s", r3.Error)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("turn 3 called resolveCanonicalDir %d times, want 0", got)
	}
	if thirdPinned := getSessionPinnedRootForTest(globalSessionPool, sid, true); thirdPinned != firstPinned {
		t.Fatalf("turn 3 did not reuse pinnedRoot handle")
	}
}

func TestPersistentSessionRootReplacementAndAncestorSymlinkSwap(t *testing.T) {
	prevRoot := getConfiguredRoot()
	setConfiguredRoot("")
	t.Cleanup(func() { setConfiguredRoot(prevRoot) })
	t.Setenv("CODE_MODE_CWD", "")

	t.Run("workspace root directory replaced by new directory", func(t *testing.T) {
		realBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		ws := filepath.Join(realBase, "ws")
		wsOld := filepath.Join(realBase, "ws_old")
		if err := os.MkdirAll(ws, 0o755); err != nil {
			t.Fatal(err)
		}
		mustWriteFile(t, filepath.Join(ws, "data.txt"), "v1\n")

		sid := "test-root-replaced-dir"
		r1 := runCodeExec(ExecRequest{
			Cwd:          ws,
			ReadOnly:     true,
			SessionId:    sid,
			ResetSession: true,
			Code:         `fs.read("data.txt")`,
		})
		if r1.Error != "" || r1.Result != "v1\n" {
			t.Fatalf("turn 1 = (%v, %q), want (v1, empty err)", r1.Result, r1.Error)
		}
		oldPinned := getSessionPinnedRootForTest(globalSessionPool, sid, true)

		if err := os.Rename(ws, wsOld); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(ws, 0o755); err != nil {
			t.Fatal(err)
		}
		mustWriteFile(t, filepath.Join(ws, "data.txt"), "v2\n")

		r2 := runCodeExec(ExecRequest{
			Cwd:       ws,
			ReadOnly:  true,
			SessionId: sid,
			Code:      `fs.read("data.txt")`,
		})
		if r2.Error != "" || r2.Result != "v2\n" {
			t.Fatalf("turn 2 = (%v, %q), want (v2, empty err)", r2.Result, r2.Error)
		}
		newPinned := getSessionPinnedRootForTest(globalSessionPool, sid, true)
		if newPinned == nil || newPinned == oldPinned {
			t.Fatalf("expected new pinnedRoot after directory replacement")
		}
		assertPinnedRootClosed(t, "replaced root old handle", oldPinned, filepath.Join(ws, "data.txt"))
	})

	t.Run("workspace root replaced by symlink escaping configuredRoot fails closed", func(t *testing.T) {
		realBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		cfgRoot := filepath.Join(realBase, "cfg")
		sub := filepath.Join(cfgRoot, "sub")
		outside := filepath.Join(realBase, "outside")
		for _, d := range []string{sub, outside} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		mustWriteFile(t, filepath.Join(sub, "data.txt"), "inside\n")
		mustWriteFile(t, filepath.Join(outside, "data.txt"), "SECRET\n")

		sid := "test-root-symlink-escape"
		r1 := runCodeExec(ExecRequest{
			ConfiguredRoot: cfgRoot,
			Cwd:            sub,
			ReadOnly:       true,
			SessionId:      sid,
			ResetSession:   true,
			Code:           `fs.read("data.txt")`,
		})
		if r1.Error != "" || r1.Result != "inside\n" {
			t.Fatalf("turn 1 = (%v, %q)", r1.Result, r1.Error)
		}
		oldPinned := getSessionPinnedRootForTest(globalSessionPool, sid, true)

		if err := os.RemoveAll(sub); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, sub); err != nil {
			t.Fatal(err)
		}

		r2 := runCodeExec(ExecRequest{
			ConfiguredRoot: cfgRoot,
			ReadOnly:       true,
			SessionId:      sid,
			Code:           `fs.read("data.txt")`,
		})
		if r2.Error == "" || !strings.Contains(r2.Error, "escapes configured workspace root") {
			t.Fatalf("turn 2 expected escape error, got result=%v err=%q", r2.Result, r2.Error)
		}
		assertPinnedRootClosed(t, "root symlink escape old handle", oldPinned, filepath.Join(sub, "data.txt"))
	})

	t.Run("ancestor symlink swap between turns fails closed", func(t *testing.T) {
		realBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		cfgRoot := filepath.Join(realBase, "cfg")
		ancestor := filepath.Join(cfgRoot, "a")
		sub := filepath.Join(ancestor, "b")
		outside := filepath.Join(realBase, "outside")
		for _, d := range []string{sub, outside} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		mustWriteFile(t, filepath.Join(sub, "data.txt"), "inside\n")

		sid := "test-ancestor-symlink-swap"
		r1 := runCodeExec(ExecRequest{
			ConfiguredRoot: cfgRoot,
			Cwd:            sub,
			ReadOnly:       true,
			SessionId:      sid,
			ResetSession:   true,
			Code:           `fs.read("data.txt")`,
		})
		if r1.Error != "" || r1.Result != "inside\n" {
			t.Fatalf("turn 1 = (%v, %q)", r1.Result, r1.Error)
		}
		oldPinned := getSessionPinnedRootForTest(globalSessionPool, sid, true)

		// Move b outside (preserving its inode on Linux) and replace ancestor a with a symlink to outside.
		movedB := filepath.Join(outside, "b")
		if err := os.Rename(sub, movedB); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(ancestor); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, ancestor); err != nil {
			t.Fatal(err)
		}

		r2 := runCodeExec(ExecRequest{
			ConfiguredRoot: cfgRoot,
			Cwd:            sub,
			ReadOnly:       true,
			SessionId:      sid,
			Code:           `fs.read("data.txt")`,
		})
		if r2.Error == "" || !strings.Contains(r2.Error, "escapes configured workspace root") {
			t.Fatalf("turn 2 expected escape error after ancestor symlink swap, got result=%v err=%q", r2.Result, r2.Error)
		}
		assertPinnedRootClosed(t, "ancestor symlink swap old handle", oldPinned, filepath.Join(sub, "data.txt"))
	})

	t.Run("non-canonical symlink cwd does not fast-path when retargeted", func(t *testing.T) {
		realBase, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		cfgRoot := filepath.Join(realBase, "cfg")
		realSub := filepath.Join(cfgRoot, "real_sub")
		linkSub := filepath.Join(cfgRoot, "link_sub")
		outside := filepath.Join(realBase, "outside")
		for _, d := range []string{realSub, outside} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		mustWriteFile(t, filepath.Join(realSub, "data.txt"), "inside\n")
		mustWriteFile(t, filepath.Join(outside, "data.txt"), "SECRET\n")
		if err := os.Symlink(realSub, linkSub); err != nil {
			t.Fatal(err)
		}

		sid := "test-noncanonical-symlink-cwd"
		r1 := runCodeExec(ExecRequest{
			ConfiguredRoot: cfgRoot,
			Cwd:            linkSub,
			ReadOnly:       true,
			SessionId:      sid,
			ResetSession:   true,
			Code:           `fs.read("data.txt")`,
		})
		if r1.Error != "" || r1.Result != "inside\n" {
			t.Fatalf("turn 1 = (%v, %q)", r1.Result, r1.Error)
		}

		// Retarget symlink cwd outside configuredRoot.
		if err := os.Remove(linkSub); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, linkSub); err != nil {
			t.Fatal(err)
		}

		r2 := runCodeExec(ExecRequest{
			ConfiguredRoot: cfgRoot,
			Cwd:            linkSub,
			ReadOnly:       true,
			SessionId:      sid,
			Code:           `fs.read("data.txt")`,
		})
		if r2.Error == "" || !strings.Contains(r2.Error, "escapes configured workspace root") {
			t.Fatalf("turn 2 expected escape error for retargeted symlink cwd, got result=%v err=%q", r2.Result, r2.Error)
		}
	})
}

func TestPersistentSessionRootCacheInvalidatesOnConfigChange(t *testing.T) {
	realBase, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws1 := filepath.Join(realBase, "ws1")
	ws2 := filepath.Join(realBase, "ws2")
	for _, d := range []string{ws1, ws2} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWriteFile(t, filepath.Join(ws1, "f.txt"), "one\n")
	mustWriteFile(t, filepath.Join(ws2, "f.txt"), "two\n")

	prevRoot := getConfiguredRoot()
	setConfiguredRoot("")
	t.Cleanup(func() { setConfiguredRoot(prevRoot) })
	t.Setenv("CODE_MODE_CWD", "")

	t.Run("req.ConfiguredRoot change invalidates cache", func(t *testing.T) {
		sid := "test-cfg-req-change"
		r1 := runCodeExec(ExecRequest{
			ConfiguredRoot: ws1,
			Cwd:            ws1,
			ReadOnly:       true,
			SessionId:      sid,
			ResetSession:   true,
			Code:           `fs.read("f.txt")`,
		})
		if r1.Error != "" || r1.Result != "one\n" {
			t.Fatalf("turn 1 = (%v, %q)", r1.Result, r1.Error)
		}
		oldPinned := getSessionPinnedRootForTest(globalSessionPool, sid, true)

		// Changing req.ConfiguredRoot to ws2 while sticky cwd is ws1 must invalidate and reject ws1.
		r2 := runCodeExec(ExecRequest{
			ConfiguredRoot: ws2,
			ReadOnly:       true,
			SessionId:      sid,
			Code:           `fs.read("f.txt")`,
		})
		if r2.Error == "" || !strings.Contains(r2.Error, "escapes configured workspace root") {
			t.Fatalf("turn 2 expected escape error after ConfiguredRoot change, got result=%v err=%q", r2.Result, r2.Error)
		}
		assertPinnedRootClosed(t, "req.ConfiguredRoot change old handle", oldPinned, filepath.Join(ws1, "f.txt"))
	})

	t.Run("setConfiguredRoot change invalidates cache", func(t *testing.T) {
		sid := "test-cfg-global-change"
		setConfiguredRoot(ws1)
		t.Cleanup(func() { setConfiguredRoot("") })

		r1 := runCodeExec(ExecRequest{
			Cwd:          ws1,
			ReadOnly:     true,
			SessionId:    sid,
			ResetSession: true,
			Code:         `fs.read("f.txt")`,
		})
		if r1.Error != "" || r1.Result != "one\n" {
			t.Fatalf("turn 1 = (%v, %q)", r1.Result, r1.Error)
		}
		oldPinned := getSessionPinnedRootForTest(globalSessionPool, sid, true)

		setConfiguredRoot(ws2)
		r2 := runCodeExec(ExecRequest{
			ReadOnly:  true,
			SessionId: sid,
			Code:      `fs.read("f.txt")`,
		})
		if r2.Error == "" || !strings.Contains(r2.Error, "escapes configured workspace root") {
			t.Fatalf("turn 2 expected escape error after setConfiguredRoot change, got result=%v err=%q", r2.Result, r2.Error)
		}
		assertPinnedRootClosed(t, "setConfiguredRoot change old handle", oldPinned, filepath.Join(ws1, "f.txt"))
	})

	t.Run("CODE_MODE_CWD env change invalidates cache", func(t *testing.T) {
		setConfiguredRoot("")
		t.Setenv("CODE_MODE_CWD", ws1)

		sid := "test-cfg-env-change"
		r1 := runCodeExec(ExecRequest{
			Cwd:          ws1,
			ReadOnly:     true,
			SessionId:    sid,
			ResetSession: true,
			Code:         `fs.read("f.txt")`,
		})
		if r1.Error != "" || r1.Result != "one\n" {
			t.Fatalf("turn 1 = (%v, %q)", r1.Result, r1.Error)
		}
		oldPinned := getSessionPinnedRootForTest(globalSessionPool, sid, true)

		t.Setenv("CODE_MODE_CWD", ws2)
		r2 := runCodeExec(ExecRequest{
			ReadOnly:  true,
			SessionId: sid,
			Code:      `fs.read("f.txt")`,
		})
		if r2.Error == "" || !strings.Contains(r2.Error, "escapes configured workspace root") {
			t.Fatalf("turn 2 expected escape error after CODE_MODE_CWD change, got result=%v err=%q", r2.Result, r2.Error)
		}
		assertPinnedRootClosed(t, "CODE_MODE_CWD change old handle", oldPinned, filepath.Join(ws1, "f.txt"))
	})
}

func TestPersistentSessionRootCacheInvalidatesAfterShell(t *testing.T) {
	realBase, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(realBase, "f.txt"), "hello\n")

	prevRoot := getConfiguredRoot()
	setConfiguredRoot("")
	t.Cleanup(func() { setConfiguredRoot(prevRoot) })
	t.Setenv("CODE_MODE_CWD", "")

	var calls atomic.Int64
	prevHook := resolveCanonicalDirHook
	resolveCanonicalDirHook = func(string) { calls.Add(1) }
	t.Cleanup(func() { resolveCanonicalDirHook = prevHook })

	allowTrue := true
	sid := "test-shell-invalidation"
	r1 := runCodeExec(ExecRequest{
		Cwd:          realBase,
		AllowShell:   &allowTrue,
		SessionId:    sid,
		ResetSession: true,
		Code:         `sh.run("echo hi").stdout.trim()`,
	})
	if r1.Error != "" || r1.Result != "hi" {
		t.Fatalf("turn 1 = (%v, %q)", r1.Result, r1.Error)
	}

	// After a shell turn, the cached pinnedRoot must have been invalidated.
	if got := getSessionPinnedRootForTest(globalSessionPool, sid, false); got != nil {
		t.Fatalf("expected pinnedRoot to be cleared after shell execution")
	}

	calls.Store(0)
	r2 := runCodeExec(ExecRequest{
		Cwd:        realBase,
		AllowShell: &allowTrue,
		SessionId:  sid,
		Code:       `fs.read("f.txt")`,
	})
	if r2.Error != "" || r2.Result != "hello\n" {
		t.Fatalf("turn 2 = (%v, %q)", r2.Result, r2.Error)
	}
	if calls.Load() == 0 {
		t.Fatalf("expected turn 2 after shell execution to re-validate workspace root from disk")
	}
}

func TestPersistentSessionPinnedRootLifecycleClosesFD(t *testing.T) {
	realBase, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	probeFile := filepath.Join(realBase, "probe.txt")
	mustWriteFile(t, probeFile, "ok\n")

	prevRoot := getConfiguredRoot()
	setConfiguredRoot("")
	t.Cleanup(func() { setConfiguredRoot(prevRoot) })
	t.Setenv("CODE_MODE_CWD", "")

	t.Run("ResetSession closes retained pinnedRoot", func(t *testing.T) {
		sid := "test-lifecycle-reset"
		r1 := runCodeExec(ExecRequest{
			Cwd:          realBase,
			ReadOnly:     true,
			SessionId:    sid,
			ResetSession: true,
			Code:         `fs.read("probe.txt")`,
		})
		if r1.Error != "" {
			t.Fatalf("turn 1 error: %s", r1.Error)
		}
		oldPinned := getSessionPinnedRootForTest(globalSessionPool, sid, true)

		r2 := runCodeExec(ExecRequest{
			Cwd:          realBase,
			ReadOnly:     true,
			SessionId:    sid,
			ResetSession: true,
			Code:         `fs.read("probe.txt")`,
		})
		if r2.Error != "" {
			t.Fatalf("turn 2 error: %s", r2.Error)
		}
		assertPinnedRootClosed(t, "ResetSession", oldPinned, probeFile)
	})

	t.Run("panic recovery closes retained pinnedRoot", func(t *testing.T) {
		sid := "test-lifecycle-panic"
		r1 := runCodeExec(ExecRequest{
			Cwd:          realBase,
			ReadOnly:     true,
			SessionId:    sid,
			ResetSession: true,
			Code:         `fs.read("probe.txt")`,
		})
		if r1.Error != "" {
			t.Fatalf("turn 1 error: %s", r1.Error)
		}
		oldPinned := getSessionPinnedRootForTest(globalSessionPool, sid, true)

		prevHook := runCodeExecTestHook
		runCodeExecTestHook = func(ExecRequest) { panic("simulated-panic") }
		t.Cleanup(func() { runCodeExecTestHook = prevHook })

		r2 := runCodeExec(ExecRequest{
			Cwd:       realBase,
			ReadOnly:  true,
			SessionId: sid,
			Code:      `fs.read("probe.txt")`,
		})
		runCodeExecTestHook = prevHook

		if !strings.Contains(r2.Error, "internal panic during execution") {
			t.Fatalf("expected panic recovery error, got %q", r2.Error)
		}
		assertPinnedRootClosed(t, "panic recovery", oldPinned, probeFile)
		if cur := getSessionPinnedRootForTest(globalSessionPool, sid, true); cur != nil {
			t.Fatalf("expected pinnedRoot to be cleared after panic recovery")
		}
	})

	t.Run("idle TTL eviction closes retained pinnedRoot", func(t *testing.T) {
		pool := newSessionPool(4, 10*time.Millisecond)
		defer pool.closeAll()

		s1 := pool.acquire("idle-1", true, false)
		s1.mu.Lock()
		pinned, err := safepath.OpenRoot(realBase)
		if err != nil {
			s1.mu.Unlock()
			t.Fatal(err)
		}
		s1.pinnedRoot = pinned
		s1.cachedAbsRoot = realBase
		s1.lastUsed = time.Now().Add(-time.Second)
		s1.mu.Unlock()

		// Acquiring a different session triggers idle TTL eviction of idle-1.
		_ = pool.acquire("idle-2", true, false)
		assertPinnedRootClosed(t, "idle TTL eviction", pinned, probeFile)
	})

	t.Run("LRU capacity eviction closes retained pinnedRoot", func(t *testing.T) {
		pool := newSessionPool(2, time.Hour)
		defer pool.closeAll()

		s1 := pool.acquire("lru-1", true, false)
		s1.mu.Lock()
		pinned1, err := safepath.OpenRoot(realBase)
		if err != nil {
			s1.mu.Unlock()
			t.Fatal(err)
		}
		s1.pinnedRoot = pinned1
		s1.cachedAbsRoot = realBase
		s1.lastUsed = time.Now().Add(-2 * time.Minute)
		s1.mu.Unlock()

		s2 := pool.acquire("lru-2", true, false)
		s2.mu.Lock()
		pinned2, err := safepath.OpenRoot(realBase)
		if err != nil {
			s2.mu.Unlock()
			t.Fatal(err)
		}
		s2.pinnedRoot = pinned2
		s2.cachedAbsRoot = realBase
		s2.lastUsed = time.Now().Add(-1 * time.Minute)
		s2.mu.Unlock()

		// Acquiring a 3rd session exceeds maxSessions=2 and evicts lru-1.
		_ = pool.acquire("lru-3", true, false)
		assertPinnedRootClosed(t, "LRU eviction", pinned1, probeFile)
		if !pinned2.VerifyIdentity() {
			t.Fatalf("expected non-evicted lru-2 pinnedRoot to remain open")
		}
	})

	t.Run("sessionPool.closeAll closes retained pinnedRoot", func(t *testing.T) {
		pool := newSessionPool(4, time.Hour)

		s1 := pool.acquire("closeall-1", true, false)
		s1.mu.Lock()
		pinned, err := safepath.OpenRoot(realBase)
		if err != nil {
			s1.mu.Unlock()
			t.Fatal(err)
		}
		s1.pinnedRoot = pinned
		s1.cachedAbsRoot = realBase
		s1.mu.Unlock()

		pool.closeAll()
		assertPinnedRootClosed(t, "sessionPool.closeAll", pinned, probeFile)
	})
}

func TestPersistentSessionPanicRecoveryReadsCommittedDiffBeforeClosingPinnedRoot(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(file, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	prevRoot := getConfiguredRoot()
	setConfiguredRoot("")
	defer setConfiguredRoot(prevRoot)

	sessionID := "panic-committed-diff-" + t.Name()
	defer globalSessionPool.closeAll()

	// Warm the session so sess.pinnedRoot is cached.
	warm := runCodeExec(ExecRequest{
		Cwd:       dir,
		SessionId: sessionID,
		Code:      "return fs.read('target.txt')",
	})
	if warm.Error != "" {
		t.Fatalf("warm turn error: %s", warm.Error)
	}

	pinnedBefore := getSessionPinnedRootForTest(globalSessionPool, sessionID, false)
	if pinnedBefore == nil {
		t.Fatal("expected cached pinnedRoot after warm turn")
	}

	// Inject a panic after committing an edit and invalidating committedData via sh.run,
	// so attachCommittedDiffs must read target.txt from disk through sb.pinnedRoot.
	sess := globalSessionPool.acquire(sessionID, false, false)
	prevHook := runCodeExecTestHook
	defer func() { runCodeExecTestHook = prevHook }()
	runCodeExecTestHook = func(_ ExecRequest) {
		_ = sess.vm.Set("triggerPanic", func() {
			panic("boom after commit")
		})
	}

	allowShell := true
	res := runCodeExec(ExecRequest{
		Cwd:        dir,
		SessionId:  sessionID,
		AllowShell: &allowShell,
		DiffMode:   "compact",
		Code:       `fs.write('target.txt', 'after\n'); fs.commit(); sh.run('true'); triggerPanic();`,
	})
	if !strings.Contains(res.Error, "internal panic during execution: boom after commit") {
		t.Fatalf("expected panic error, got: %q", res.Error)
	}
	if len(res.Diffs) == 0 {
		t.Fatalf("expected committed diff to be attached on panic, got none")
	}
	joinedDiffs := strings.Join(res.Diffs, "\n")
	if strings.Contains(joinedDiffs, "diff skipped") || strings.Contains(joinedDiffs, "root directory is closed") {
		t.Fatalf("expected real diff read via open pinnedRoot, got: %s", joinedDiffs)
	}
	if !strings.Contains(joinedDiffs, "+after") {
		t.Fatalf("expected diff to contain +after, got: %s", joinedDiffs)
	}

	// Verify the old pinnedRoot was still closed after panic recovery finished.
	assertPinnedRootClosed(t, "panic recovery after diff", pinnedBefore, file)
}
