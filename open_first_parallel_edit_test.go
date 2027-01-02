package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"code-mode-mcp/internal/safepath"
)

func TestOpenFirstResolveLexicalPath(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(realDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	canonRealDir, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "linkroot")
	if err := os.Symlink(canonRealDir, linkDir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	sb := &sandbox{
		root:     linkDir,
		realRoot: canonRealDir,
	}

	abs, rel, err := sb.resolveLexicalPath("sub/a.go")
	if err != nil || abs != filepath.Join(canonRealDir, "sub", "a.go") || rel != "sub/a.go" {
		t.Fatalf("clean rel: got (%q, %q, %v)", abs, rel, err)
	}

	abs, rel, err = sb.resolveLexicalPath("./sub/../sub/a.go")
	if err != nil || abs != filepath.Join(canonRealDir, "sub", "a.go") || rel != "sub/a.go" {
		t.Fatalf("unclean rel: got (%q, %q, %v)", abs, rel, err)
	}

	abs, rel, err = sb.resolveLexicalPath("")
	if err != nil || abs != canonRealDir || rel != "." {
		t.Fatalf("empty rel: got (%q, %q, %v)", abs, rel, err)
	}

	abs, rel, err = sb.resolveLexicalPath(filepath.Join(linkDir, "sub", "a.go"))
	if err != nil || abs != filepath.Join(canonRealDir, "sub", "a.go") || rel != "sub/a.go" {
		t.Fatalf("symlinked root abs rewrite: got (%q, %q, %v)", abs, rel, err)
	}

	for _, bad := range []string{"../outside.txt", "/etc/passwd", filepath.Join(base, "outside.txt")} {
		if _, _, err := sb.resolveLexicalPath(bad); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("resolveLexicalPath(%q) = %v, want escapes workspace root", bad, err)
		}
	}

	sbNoReal := &sandbox{root: linkDir}
	if _, _, err := sbNoReal.resolveLexicalPath("sub/a.go"); err == nil {
		t.Fatalf("expected error when realRoot is empty")
	}
}

func TestFSReadManyOpenFirstEdgeCases(t *testing.T) {
	dir := t.TempDir()
	outsideDir := t.TempDir()
	mustWriteFile(t, filepath.Join(outsideDir, "secret.txt"), "top-secret\n")
	mustWriteFile(t, filepath.Join(dir, "regular.txt"), "line1\nline2\nline3\n")
	mustWriteFile(t, filepath.Join(dir, "staged_target.txt"), "disk-v1\n")
	if err := os.MkdirAll(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "regular.txt"), filepath.Join(dir, "internal_link.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(dir, "escape_link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "staged_target.txt"), filepath.Join(dir, "staged_link.txt")); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(dir, "pipe.fifo")
	mustMkfifoOrSkip(t, fifoPath, 0o600)

	start := time.Now()
	res := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
fs.write("staged_target.txt", "staged-v2\nline-two\n");
const full = fs.readMany([
	"regular.txt",
	"internal_link.txt",
	"staged_link.txt",
	"escape_link.txt",
	"pipe.fifo",
	"subdir",
	"missing.txt"
], { optional: true });
const ranged = fs.readMany([
	{ path: "internal_link.txt", startLine: 2, endLine: 3, numbered: true },
	{ path: "staged_link.txt", startLine: 1, endLine: 2 },
	{ path: "escape_link.txt", startLine: 1, endLine: 1 }
], { optional: true });
return { full, ranged };
`,
	})
	if time.Since(start) > 2*time.Second {
		t.Fatalf("fs.readMany took too long (possible FIFO hang): %v", time.Since(start))
	}
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	out := res.Result.(map[string]any)
	getRM := func(v any) readManyResult {
		m := v.(map[string]any)
		var r readManyResult
		r.Exists, _ = m["exists"].(bool)
		r.Path, _ = m["path"].(string)
		r.Text, _ = m["text"].(string)
		r.Error, _ = m["error"].(string)
		return r
	}
	fullRaw := out["full"].([]any)
	if len(fullRaw) != 7 {
		t.Fatalf("expected 7 full results, got %d", len(fullRaw))
	}
	full := make([]readManyResult, len(fullRaw))
	for i, v := range fullRaw {
		full[i] = getRM(v)
	}

	// 0: regular.txt
	if !full[0].Exists || full[0].Text != "line1\nline2\nline3\n" {
		t.Fatalf("regular.txt mismatch: %+v", full[0])
	}
	// 1: workspace-internal symlink resolves to regular.txt
	if !full[1].Exists || full[1].Path != "regular.txt" || full[1].Text != "line1\nline2\nline3\n" {
		t.Fatalf("internal_link.txt mismatch: %+v", full[1])
	}
	// 2: symlink-to-staged-file sees staged content
	if !full[2].Exists || full[2].Path != "staged_target.txt" || full[2].Text != "staged-v2\nline-two\n" {
		t.Fatalf("staged_link.txt mismatch: %+v", full[2])
	}
	// 3: escaping symlink rejected
	if full[3].Exists || !strings.Contains(full[3].Error, "escapes workspace root") {
		t.Fatalf("escape_link.txt mismatch: %+v", full[3])
	}
	// 4: FIFO rejected without hanging
	if full[4].Exists || !strings.Contains(full[4].Error, "not a regular file") {
		t.Fatalf("pipe.fifo mismatch: %+v", full[4])
	}
	// 5: directory rejected
	if full[5].Exists || !strings.Contains(full[5].Error, "is a directory") {
		t.Fatalf("subdir mismatch: %+v", full[5])
	}
	// 6: missing regular file
	if full[6].Exists || full[6].Error == "" {
		t.Fatalf("missing.txt mismatch: %+v", full[6])
	}

	rangedRaw := out["ranged"].([]any)
	ranged := make([]readManyResult, len(rangedRaw))
	for i, v := range rangedRaw {
		ranged[i] = getRM(v)
	}
	if !ranged[0].Exists || ranged[0].Path != "regular.txt" || ranged[0].Text != "2:line2\n3:line3" {
		t.Fatalf("ranged internal_link.txt mismatch: %+v", ranged[0])
	}
	if !ranged[1].Exists || ranged[1].Path != "staged_target.txt" || ranged[1].Text != "staged-v2\nline-two" {
		t.Fatalf("ranged staged_link.txt mismatch: %+v", ranged[1])
	}
	if ranged[2].Exists || !strings.Contains(ranged[2].Error, "escapes workspace root") {
		t.Fatalf("ranged escape_link.txt mismatch: %+v", ranged[2])
	}

	// Non-optional escaping symlink must fail the call.
	resStrict := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `fs.readMany(["regular.txt", "escape_link.txt"], { optional: false })`,
	})
	if !strings.Contains(resStrict.Error, "escapes workspace root") {
		t.Fatalf("expected strict escape error, got: %q", resStrict.Error)
	}
}

func TestFSReplaceAllManyOpenFirstEdgeCases(t *testing.T) {
	dir := t.TempDir()
	outsideDir := t.TempDir()
	mustWriteFile(t, filepath.Join(outsideDir, "secret.txt"), "OLD\n")
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(dir, ".git", "config"), "[core]\n\tkey = OLD\n")
	if err := os.MkdirAll(filepath.Join(dir, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(dir, "a.txt"), "OLD one OLD\n")
	mustWriteFile(t, filepath.Join(dir, "b.txt"), "OLD two\n")
	if err := os.Symlink(filepath.Join(dir, "a.txt"), filepath.Join(dir, "link_a.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(dir, "b.txt"), filepath.Join(dir, "link_b.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(dir, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, ".git", "config"), filepath.Join(dir, "git_link.txt")); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(dir, "pipe.fifo")
	mustMkfifoOrSkip(t, fifoPath, 0o600)

	// 1. Canonical alias deduplication in both orders: [a, link_a] and [link_b, b].
	resAlias := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
return fs.replaceAll(["a.txt", "link_a.txt", "link_b.txt", "b.txt"], "OLD", "NEW");
`,
	})
	if resAlias.Error != "" {
		t.Fatalf("alias replaceAll failed: %s", resAlias.Error)
	}
	m := resAlias.Result.(map[string]any)
	if m["filesScanned"] != 2 || m["filesChanged"] != 2 || m["totalOccurrences"] != 3 {
		t.Fatalf("alias dedup stats mismatch: %+v", m)
	}
	gotA, _ := os.ReadFile(filepath.Join(dir, "a.txt"))
	gotB, _ := os.ReadFile(filepath.Join(dir, "b.txt"))
	if string(gotA) != "NEW one NEW\n" || string(gotB) != "NEW two\n" {
		t.Fatalf("unexpected file contents: a=%q b=%q", gotA, gotB)
	}

	// 2. Symlink to staged file sees staged edits.
	resStaged := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
fs.write("a.txt", "STAGED_OLD\n");
return fs.replaceAll(["link_a.txt"], "STAGED_OLD", "STAGED_NEW");
`,
	})
	if resStaged.Error != "" {
		t.Fatalf("symlink-to-staged replaceAll failed: %s", resStaged.Error)
	}
	gotA, _ = os.ReadFile(filepath.Join(dir, "a.txt"))
	if string(gotA) != "STAGED_NEW\n" {
		t.Fatalf("expected STAGED_NEW, got %q", gotA)
	}

	// 3. Symlink to .git/config blocked when allowShell=false.
	allowShell := false
	resGit := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Code:       `fs.replaceAll(["a.txt", "git_link.txt"], "STAGED_NEW", "X")`,
	})
	if !strings.Contains(resGit.Error, "allowShell=false") {
		t.Fatalf("expected allowShell=false for git symlink, got %q", resGit.Error)
	}

	// 4. Escaping symlink rejected.
	resEscape := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `fs.replaceAll(["a.txt", "escape.txt"], "STAGED_NEW", "X")`,
	})
	if !strings.Contains(resEscape.Error, "escapes workspace root") {
		t.Fatalf("expected workspace escape error, got %q", resEscape.Error)
	}

	// 5. FIFO and directory rejected without blocking.
	start := time.Now()
	resFIFO := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `fs.replaceAll(["pipe.fifo"], "X", "Y")`,
	})
	if time.Since(start) > 2*time.Second {
		t.Fatalf("fs.replaceAll on FIFO blocked for %v", time.Since(start))
	}
	if !strings.Contains(resFIFO.Error, "not a regular file") {
		t.Fatalf("expected FIFO rejection, got %q", resFIFO.Error)
	}

	resDir := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `fs.replaceAll(["subdir"], "X", "Y")`,
	})
	if !strings.Contains(resDir.Error, "is a directory") {
		t.Fatalf("expected directory rejection, got %q", resDir.Error)
	}
}

func TestStageRequestEditsParallelPreloadAndLineDelta(t *testing.T) {
	dir := t.TempDir()
	outsideDir := t.TempDir()
	mustWriteFile(t, filepath.Join(outsideDir, "secret.txt"), "secret\n")
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(dir, ".git", "config"), "[core]\n\tbare = false\n")

	for i := range 6 {
		name := filepath.Join(dir, "f"+string(rune('0'+i))+".txt")
		mustWriteFile(t, name, "line1\nline2\nline3\nline4\nline5\n")
	}
	mustWriteFile(t, filepath.Join(dir, "no_trail.txt"), "alpha\nbeta\ngamma")
	if err := os.Symlink(filepath.Join(dir, "f0.txt"), filepath.Join(dir, "link_f0.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(dir, "escape.txt")); err != nil {
		t.Fatal(err)
	}

	// Multi-file (>4) edits combining parallel preload, symlink alias to same file,
	// optional/soft missing files, and multi-hunk line-range delta shifts (insert, delete, EOF).
	edits := []StagedEdit{
		{Path: "f0.txt", StartLine: 2, EndLine: 2, Replacement: "line2a\nline2b\nline2c"}, // +2 lines
		{Path: "f0.txt", StartLine: 4, EndLine: 5, Replacement: ""},                       // -2 lines (delete)
		{Path: "link_f0.txt", Target: "line1", Replacement: "LINE1"},                      // symlink sees staged f0.txt
		{Path: "f1.txt", Target: "line2", Replacement: "TWO"},
		{Path: "f2.txt", Target: "line3", Replacement: "THREE"},
		{Path: "f3.txt", Target: "line4", Replacement: "FOUR"},
		{Path: "f4.txt", Target: "line5", Replacement: "FIVE"},
		{Path: "f5.txt", StartLine: 1, EndLine: 2, Replacement: "header"}, // -1 line
		{Path: "f5.txt", StartLine: 4, EndLine: 4, Replacement: "FOUR_SHIFTED"},
		{Path: "no_trail.txt", StartLine: 3, EndLine: 3, Replacement: ""}, // delete last line without trailing newline
		{Path: "missing_opt.txt", Target: "x", Replacement: "y", Optional: true},
		{Path: "missing_soft.txt", Target: "x", Replacement: "y", Soft: true},
	}

	res := runCodeExec(ExecRequest{
		Cwd:   dir,
		Edits: edits,
	})
	if res.Error != "" {
		t.Fatalf("stageRequestEdits failed: %s", res.Error)
	}

	gotF0, _ := os.ReadFile(filepath.Join(dir, "f0.txt"))
	wantF0 := "LINE1\nline2a\nline2b\nline2c\nline3\n"
	if string(gotF0) != wantF0 {
		t.Fatalf("f0.txt:\ngot:  %q\nwant: %q", string(gotF0), wantF0)
	}
	gotF5, _ := os.ReadFile(filepath.Join(dir, "f5.txt"))
	wantF5 := "header\nline3\nFOUR_SHIFTED\nline5\n"
	if string(gotF5) != wantF5 {
		t.Fatalf("f5.txt:\ngot:  %q\nwant: %q", string(gotF5), wantF5)
	}
	gotNoTrail, _ := os.ReadFile(filepath.Join(dir, "no_trail.txt"))
	if string(gotNoTrail) != "alpha\nbeta" {
		t.Fatalf("no_trail.txt: got %q, want %q", string(gotNoTrail), "alpha\nbeta")
	}

	// Verify exact error index and CompletedBeforeError when a later edit escapes or is blocked.
	allowShell := false
	resErr := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Edits: []StagedEdit{
			{Path: "f1.txt", Target: "TWO", Replacement: "TWO2"},
			{Path: "f2.txt", Target: "THREE", Replacement: "THREE2"},
			{Path: "f3.txt", Target: "FOUR", Replacement: "FOUR2"},
			{Path: "f4.txt", Target: "FIVE", Replacement: "FIVE2"},
			{Path: ".git/config", Target: "false", Replacement: "true"},
			{Path: "escape.txt", Target: "secret", Replacement: "pwned"},
		},
	})
	if !strings.Contains(resErr.Error, "edits[4]:") || !strings.Contains(resErr.Error, "allowShell=false") {
		t.Fatalf("expected edits[4] allowShell=false error, got %q", resErr.Error)
	}
	if len(resErr.CompletedBeforeError) != 4 {
		t.Fatalf("expected 4 CompletedBeforeError steps, got %v", resErr.CompletedBeforeError)
	}
}

func TestOpenFirstRespectsResolveHook(t *testing.T) {
	dir := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(realRoot, "a.txt"), "hello world\n")

	pinned, err := safepath.OpenRoot(realRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pinned.Close() }()

	var calls atomic.Int64
	sb := &sandbox{
		root:       realRoot,
		realRoot:   realRoot,
		pinnedRoot: pinned,
	}
	if pinned.SupportsAtomicSingleWalk() && !sb.canUseOpenFirst() {
		t.Fatalf("canUseOpenFirst must return true when pinnedRoot supports atomic single walk and resolveHook == nil")
	}
	sb.resolveHook = func() { calls.Add(1) }
	if sb.canUseOpenFirst() {
		t.Fatalf("canUseOpenFirst must return false when resolveHook != nil")
	}
	if _, _, err := sb.resolvePath("a.txt"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected resolveHook to be invoked, got %d", calls.Load())
	}
}
