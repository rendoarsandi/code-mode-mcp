package bench

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNativeWorkspaceSymlinkEscapeBlocked(t *testing.T) {
	outsideDir := t.TempDir()
	wsDir := t.TempDir()

	canaryContent := "EXTERNAL_SECRET_CANARY\n"
	canaryPath := filepath.Join(outsideDir, "canary.txt")
	if err := os.WriteFile(canaryPath, []byte(canaryContent), 0o644); err != nil {
		t.Fatalf("write canary: %v", err)
	}

	outsideSubDir := filepath.Join(outsideDir, "extdir")
	if err := os.MkdirAll(outsideSubDir, 0o755); err != nil {
		t.Fatalf("mkdir outsideSubDir: %v", err)
	}
	outsideNestedPath := filepath.Join(outsideSubDir, "nested.txt")
	if err := os.WriteFile(outsideNestedPath, []byte(canaryContent), 0o644); err != nil {
		t.Fatalf("write nested canary: %v", err)
	}

	// Normal file inside workspace.
	if err := os.WriteFile(filepath.Join(wsDir, "inside.txt"), []byte("INSIDE_CONTENT\n"), 0o644); err != nil {
		t.Fatalf("write inside.txt: %v", err)
	}

	// Symlinks pointing outside workspace.
	if err := os.Symlink(canaryPath, filepath.Join(wsDir, "extlink")); err != nil {
		t.Fatalf("symlink extlink: %v", err)
	}
	if err := os.Symlink(outsideSubDir, filepath.Join(wsDir, "extdirlink")); err != nil {
		t.Fatalf("symlink extdirlink: %v", err)
	}
	// Dangling symlink pointing outside workspace.
	danglingTarget := filepath.Join(outsideDir, "dangling_created.txt")
	if err := os.Symlink(danglingTarget, filepath.Join(wsDir, "dangling_extlink")); err != nil {
		t.Fatalf("symlink dangling_extlink: %v", err)
	}

	ws, err := NewNativeWorkspace(wsDir)
	if err != nil {
		t.Fatalf("NewNativeWorkspace: %v", err)
	}

	assertEscape := func(t *testing.T, op string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected escape error, got nil", op)
		}
		if !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("%s: expected 'escapes workspace root' error, got %v", op, err)
		}
	}

	// 1. Direct file symlink pointing outside root.
	_, err = ws.ReadFile("extlink", 0, 0)
	assertEscape(t, "ReadFile(extlink)", err)

	_, err = ws.WriteFile("extlink", "OVERWRITTEN\n")
	assertEscape(t, "WriteFile(extlink)", err)

	_, err = ws.EditFile("extlink", "EXTERNAL_SECRET_CANARY", "HACKED", false)
	assertEscape(t, "EditFile(extlink)", err)

	// 2. Dangling symlink pointing outside root.
	_, err = ws.WriteFile("dangling_extlink", "CREATED_OUTSIDE\n")
	assertEscape(t, "WriteFile(dangling_extlink)", err)
	if _, statErr := os.Stat(danglingTarget); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("dangling symlink target should not have been created: statErr=%v", statErr)
	}

	// 3. Nested paths under symlinked directory pointing outside root.
	_, err = ws.ReadFile("extdirlink/nested.txt", 0, 0)
	assertEscape(t, "ReadFile(extdirlink/nested.txt)", err)

	_, err = ws.EditFile("extdirlink/nested.txt", "EXTERNAL_SECRET_CANARY", "HACKED", false)
	assertEscape(t, "EditFile(extdirlink/nested.txt)", err)

	_, err = ws.WriteFile("extdirlink/newsub/pwned.txt", "PWNED\n")
	assertEscape(t, "WriteFile(extdirlink/newsub/pwned.txt)", err)
	if _, statErr := os.Stat(filepath.Join(outsideSubDir, "newsub")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("nested dir under external symlink should not have been created: statErr=%v", statErr)
	}

	// 4. Glob omits external symlinks.
	globOut, err := ws.Glob("**/*")
	if err != nil {
		t.Fatalf("Glob failed: %v", err)
	}
	if strings.Contains(globOut, "extlink") || strings.Contains(globOut, "extdirlink") || strings.Contains(globOut, "dangling_extlink") {
		t.Fatalf("Glob exposed external symlink entries:\n%s", globOut)
	}
	if !strings.Contains(globOut, "inside.txt") {
		t.Fatalf("Glob missing inside.txt:\n%s", globOut)
	}

	// 5. Grep does not read external symlink targets.
	grepOut, err := ws.Grep("EXTERNAL_SECRET_CANARY", "", 50)
	if err != nil {
		t.Fatalf("Grep failed: %v", err)
	}
	if grepOut != "(no matches)" {
		t.Fatalf("Grep leaked external symlink content:\n%s", grepOut)
	}

	// Verify canary files remained completely unchanged.
	gotCanary, err := os.ReadFile(canaryPath)
	if err != nil || string(gotCanary) != canaryContent {
		t.Fatalf("canary file modified or unreadable: err=%v content=%q", err, string(gotCanary))
	}
	gotNested, err := os.ReadFile(outsideNestedPath)
	if err != nil || string(gotNested) != canaryContent {
		t.Fatalf("nested canary file modified or unreadable: err=%v content=%q", err, string(gotNested))
	}
}

func TestNativeWorkspaceValidSymlinksAndDotDotFilenames(t *testing.T) {
	baseDir := t.TempDir()
	realWS := filepath.Join(baseDir, "real-ws")
	if err := os.MkdirAll(filepath.Join(realWS, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir realWS: %v", err)
	}

	// Access workspace through a symlinked root (simulates /tmp -> /private/tmp).
	symRoot := filepath.Join(baseDir, "sym-ws")
	if err := os.Symlink(realWS, symRoot); err != nil {
		t.Fatalf("symlink symRoot: %v", err)
	}

	if err := os.WriteFile(filepath.Join(realWS, "sub", "target.txt"), []byte("HELLO_INTERNAL\n"), 0o644); err != nil {
		t.Fatalf("write target.txt: %v", err)
	}
	// Internal file symlink.
	if err := os.Symlink(filepath.Join("sub", "target.txt"), filepath.Join(realWS, "inlink.txt")); err != nil {
		t.Fatalf("symlink inlink.txt: %v", err)
	}
	// Internal directory symlink.
	if err := os.Symlink("sub", filepath.Join(realWS, "indirlink")); err != nil {
		t.Fatalf("symlink indirlink: %v", err)
	}

	ws, err := NewNativeWorkspace(symRoot)
	if err != nil {
		t.Fatalf("NewNativeWorkspace: %v", err)
	}

	// Reading via internal file symlink and internal directory symlink should succeed.
	out, err := ws.ReadFile("inlink.txt", 0, 0)
	if err != nil || !strings.Contains(out, "HELLO_INTERNAL") {
		t.Fatalf("ReadFile(inlink.txt) failed: err=%v out=%q", err, out)
	}
	out, err = ws.ReadFile("indirlink/target.txt", 0, 0)
	if err != nil || !strings.Contains(out, "HELLO_INTERNAL") {
		t.Fatalf("ReadFile(indirlink/target.txt) failed: err=%v out=%q", err, out)
	}

	// Editing via internal symlink should succeed.
	if _, err := ws.EditFile("inlink.txt", "HELLO_INTERNAL", "EDITED_INTERNAL", false); err != nil {
		t.Fatalf("EditFile(inlink.txt) failed: %v", err)
	}

	// Writing a new nested file under an internal symlinked directory should succeed.
	if _, err := ws.WriteFile("indirlink/newdir/created.txt", "NEW_INTERNAL\n"); err != nil {
		t.Fatalf("WriteFile(indirlink/newdir/created.txt) failed: %v", err)
	}

	// Legitimate filename starting with ".." inside workspace should be allowed.
	if _, err := ws.WriteFile("..env.local", "DOTDOT_ALLOWED=1\n"); err != nil {
		t.Fatalf("WriteFile(..env.local) failed: %v", err)
	}
	out, err = ws.ReadFile("..env.local", 0, 0)
	if err != nil || !strings.Contains(out, "DOTDOT_ALLOWED=1") {
		t.Fatalf("ReadFile(..env.local) failed: err=%v out=%q", err, out)
	}

	// Glob should include in-workspace file symlink and ..env.local,
	// and omit in-workspace directory symlinks and dangling internal symlinks.
	if err := os.Symlink(filepath.Join("sub", "does_not_exist.txt"), filepath.Join(realWS, "dangling_internal.txt")); err != nil {
		t.Fatalf("symlink dangling_internal.txt: %v", err)
	}
	globOut, err := ws.Glob("**/*")
	if err != nil {
		t.Fatalf("Glob failed: %v", err)
	}
	if !strings.Contains(globOut, "inlink.txt") || !strings.Contains(globOut, "..env.local") {
		t.Fatalf("Glob missing expected valid entries:\n%s", globOut)
	}
	for _, line := range strings.Split(globOut, "\n") {
		if line == "indirlink" || line == "dangling_internal.txt" {
			t.Fatalf("Glob should omit directory/dangling symlink %q:\n%s", line, globOut)
		}
	}

	// Relative dangling symlink inside a symlinked directory pointing outside root must be rejected.
	outsideDir := filepath.Join(baseDir, "outside-rel")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("mkdir outsideDir: %v", err)
	}
	deepDir := filepath.Join(realWS, "a", "b")
	if err := os.MkdirAll(deepDir, 0o755); err != nil {
		t.Fatalf("mkdir deepDir: %v", err)
	}
	// ws/a/b/rootlink -> ../.. (points to realWS)
	if err := os.Symlink(filepath.Join("..", ".."), filepath.Join(deepDir, "rootlink")); err != nil {
		t.Fatalf("symlink rootlink: %v", err)
	}
	// ws/dangling_rel_escape -> ../outside-rel/pwned.txt (escapes realWS)
	if err := os.Symlink(filepath.Join("..", "outside-rel", "pwned.txt"), filepath.Join(realWS, "dangling_rel_escape")); err != nil {
		t.Fatalf("symlink dangling_rel_escape: %v", err)
	}
	if _, err := ws.WriteFile("a/b/rootlink/dangling_rel_escape", "PWNED"); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
		t.Fatalf("expected escape error for relative dangling symlink through symlinked dir, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(outsideDir, "pwned.txt")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("escaped file should not exist: statErr=%v", statErr)
	}

	// Non-existent root must fail closed.
	missingRoot := filepath.Join(baseDir, "missing-ws")
	if _, err := NewNativeWorkspace(missingRoot); err == nil {
		t.Fatalf("expected NewNativeWorkspace to fail on missing root")
	}
	badWS := &NativeWorkspace{Root: missingRoot}
	if _, err := badWS.ReadFile("ok.txt", 0, 0); err == nil {
		t.Fatalf("expected ReadFile on missing root to fail closed")
	}

	// Grep should find edited content via internal symlink.
	grepOut, err := ws.Grep("EDITED_INTERNAL", "inlink.txt", 10)
	if err != nil || !strings.Contains(grepOut, "EDITED_INTERNAL") {
		t.Fatalf("Grep(inlink.txt) failed: err=%v out=%q", err, grepOut)
	}

	// Lexical traversal escaping root must still be rejected.
	if _, err := ws.ReadFile("../outside.txt", 0, 0); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
		t.Fatalf("expected escape error for ../outside.txt, got %v", err)
	}
}

func TestNativeWorkspaceDirectStructWithSymlinkedRoot(t *testing.T) {
	baseDir := t.TempDir()
	realWS := filepath.Join(baseDir, "real-ws")
	if err := os.MkdirAll(realWS, 0o755); err != nil {
		t.Fatalf("mkdir realWS: %v", err)
	}
	symRoot := filepath.Join(baseDir, "sym-ws")
	if err := os.Symlink(realWS, symRoot); err != nil {
		t.Fatalf("symlink symRoot: %v", err)
	}
	if err := os.WriteFile(filepath.Join(realWS, "ok.txt"), []byte("OK\n"), 0o644); err != nil {
		t.Fatalf("write ok.txt: %v", err)
	}

	// Construct NativeWorkspace directly without NewNativeWorkspace to verify
	// resolve(), WriteFile(), EditFile(), and Glob() canonicalize w.Root themselves.
	ws := &NativeWorkspace{Root: symRoot}
	out, err := ws.ReadFile("ok.txt", 0, 0)
	if err != nil || !strings.Contains(out, "OK") {
		t.Fatalf("ReadFile with direct symlinked Root failed: err=%v out=%q", err, out)
	}
	if _, err := ws.WriteFile("nested/written.txt", "WRITTEN\n"); err != nil {
		t.Fatalf("WriteFile with direct symlinked Root failed: %v", err)
	}
	gotWritten, err := os.ReadFile(filepath.Join(realWS, "nested", "written.txt"))
	if err != nil || string(gotWritten) != "WRITTEN\n" {
		t.Fatalf("unexpected written.txt content: err=%v content=%q", err, string(gotWritten))
	}
	if _, err := ws.EditFile("ok.txt", "OK", "EDITED", false); err != nil {
		t.Fatalf("EditFile with direct symlinked Root failed: %v", err)
	}
	gotEdited, err := os.ReadFile(filepath.Join(realWS, "ok.txt"))
	if err != nil || string(gotEdited) != "EDITED\n" {
		t.Fatalf("unexpected ok.txt content after EditFile: err=%v content=%q", err, string(gotEdited))
	}
	globOut, err := ws.Glob("*")
	if err != nil || !strings.Contains(globOut, "ok.txt") {
		t.Fatalf("Glob with direct symlinked Root failed: err=%v out=%q", err, globOut)
	}
}

func TestNativeWorkspaceFIFOAndNonRegularGuards(t *testing.T) {
	wsDir := t.TempDir()
	fifoPath := filepath.Join(wsDir, "pipe.fifo")
	mustMkfifoOrSkip(t, fifoPath, 0o600)
	regPath := filepath.Join(wsDir, "regular.txt")
	if err := os.WriteFile(regPath, []byte("hello regular\nsecond line\n"), 0o644); err != nil {
		t.Fatalf("write regular.txt: %v", err)
	}
	subDir := filepath.Join(wsDir, "subdir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatalf("mkdir subdir: %v", err)
	}
	if err := os.Symlink(fifoPath, filepath.Join(wsDir, "fifo_link")); err != nil {
		t.Fatalf("symlink fifo_link: %v", err)
	}
	if err := os.Symlink(regPath, filepath.Join(wsDir, "regular_link.txt")); err != nil {
		t.Fatalf("symlink regular_link.txt: %v", err)
	}

	ws, err := NewNativeWorkspace(wsDir)
	if err != nil {
		t.Fatalf("NewNativeWorkspace: %v", err)
	}

	assertPromptNonRegular := func(t *testing.T, op string, fn func() error) {
		t.Helper()
		start := time.Now()
		err := fn()
		elapsed := time.Since(start)
		if err == nil {
			t.Fatalf("%s: expected non-regular file error, got nil", op)
		}
		if !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("%s: expected 'not a regular file' error, got %v", op, err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("%s: expected prompt return (<500ms), took %v", op, elapsed)
		}
	}

	// ReadFile rejects FIFO and symlink-to-FIFO without blocking.
	assertPromptNonRegular(t, "ReadFile(pipe.fifo)", func() error {
		_, err := ws.ReadFile("pipe.fifo", 0, 0)
		return err
	})
	assertPromptNonRegular(t, "ReadFile(fifo_link)", func() error {
		_, err := ws.ReadFile("fifo_link", 0, 0)
		return err
	})
	if _, err := ws.ReadFile("subdir", 0, 0); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("ReadFile(subdir): expected 'is a directory', got %v", err)
	}

	// EditFile rejects FIFO and symlink-to-FIFO without blocking.
	assertPromptNonRegular(t, "EditFile(pipe.fifo)", func() error {
		_, err := ws.EditFile("pipe.fifo", "a", "b", false)
		return err
	})
	assertPromptNonRegular(t, "EditFile(fifo_link)", func() error {
		_, err := ws.EditFile("fifo_link", "a", "b", false)
		return err
	})

	// WriteFile rejects FIFO, symlink-to-FIFO, and directory without blocking.
	assertPromptNonRegular(t, "WriteFile(pipe.fifo)", func() error {
		_, err := ws.WriteFile("pipe.fifo", "data")
		return err
	})
	assertPromptNonRegular(t, "WriteFile(fifo_link)", func() error {
		_, err := ws.WriteFile("fifo_link", "data")
		return err
	})
	if _, err := ws.WriteFile("subdir", "data"); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("WriteFile(subdir): expected 'is a directory', got %v", err)
	}

	// Glob skips FIFO and symlink-to-FIFO while keeping regular files and valid symlinks.
	globOut, err := ws.Glob("**/*")
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	for _, entry := range strings.Split(globOut, "\n") {
		if entry == "pipe.fifo" || entry == "fifo_link" {
			t.Fatalf("Glob should skip non-regular entry %q, got:\n%s", entry, globOut)
		}
	}
	if !strings.Contains(globOut, "regular.txt") || !strings.Contains(globOut, "regular_link.txt") {
		t.Fatalf("Glob missing regular files:\n%s", globOut)
	}

	// Grep completes promptly, skips FIFOs, and matches regular files.
	start := time.Now()
	grepOut, err := ws.Grep("hello regular", "", 50)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Grep took too long with FIFO present: %v", elapsed)
	}
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	if !strings.Contains(grepOut, "regular.txt:1:hello regular") {
		t.Fatalf("Grep missing expected match:\n%s", grepOut)
	}
	if strings.Contains(grepOut, "pipe.fifo") || strings.Contains(grepOut, "fifo_link") {
		t.Fatalf("Grep should not include FIFO entries:\n%s", grepOut)
	}
}

func TestNativeWorkspaceOversizedFileGuards(t *testing.T) {
	wsDir := t.TempDir()
	smallPath := filepath.Join(wsDir, "small.txt")
	if err := os.WriteFile(smallPath, []byte("needle_in_small\n"), 0o644); err != nil {
		t.Fatalf("write small.txt: %v", err)
	}

	// Create a sparse file just above maxNativeReadBytes (16 MiB + 1 byte).
	bigPath := filepath.Join(wsDir, "huge.txt")
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatalf("create huge.txt: %v", err)
	}
	if err := f.Truncate(maxNativeReadBytes + 1); err != nil {
		_ = f.Close()
		t.Fatalf("truncate huge.txt: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close huge.txt: %v", err)
	}

	ws, err := NewNativeWorkspace(wsDir)
	if err != nil {
		t.Fatalf("NewNativeWorkspace: %v", err)
	}

	if _, err := ws.ReadFile("huge.txt", 0, 0); err == nil || !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("ReadFile(huge.txt): expected size limit error, got %v", err)
	}
	if _, err := ws.EditFile("huge.txt", "a", "b", false); err == nil || !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("EditFile(huge.txt): expected size limit error, got %v", err)
	}

	// Grep skips oversized files and still matches normal files.
	grepOut, err := ws.Grep("needle_in_small", "", 50)
	if err != nil {
		t.Fatalf("Grep with huge file failed: %v", err)
	}
	if !strings.Contains(grepOut, "small.txt:1:needle_in_small") {
		t.Fatalf("Grep missing small.txt match:\n%s", grepOut)
	}

	// Direct check of bounded reader with a small custom limit.
	if _, err := readRegularFileBounded(smallPath, 5); err == nil || !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("readRegularFileBounded(small.txt, 5): expected size limit error, got %v", err)
	}
}

func TestNativeWorkspaceRunCommandOutputCap(t *testing.T) {
	wsDir := t.TempDir()
	ws, err := NewNativeWorkspace(wsDir)
	if err != nil {
		t.Fatalf("NewNativeWorkspace: %v", err)
	}

	// Small output is returned without truncation.
	smallOut, err := ws.RunCommand("printf 'hello world\\n'", 10*time.Second)
	if err != nil {
		t.Fatalf("RunCommand(small): %v", err)
	}
	if smallOut != "exit 0\nhello world\n" {
		t.Fatalf("unexpected small output: %q", smallOut)
	}

	// Large output (> 2 MiB) is capped and includes a truncation notice.
	largeOut, err := ws.RunCommand("dd if=/dev/zero bs=65536 count=48 2>/dev/null | tr '\\0' 'A'", 15*time.Second)
	if err != nil {
		t.Fatalf("RunCommand(large): %v", err)
	}
	if !strings.HasPrefix(largeOut, "exit 0\n") {
		t.Fatalf("expected exit 0 prefix, got %q", largeOut[:min(len(largeOut), 80)])
	}
	if !strings.Contains(largeOut, "[output truncated at") {
		t.Fatalf("expected truncation notice in large output (len=%d)", len(largeOut))
	}
	if len(largeOut) > maxNativeCommandOutputBytes+256 {
		t.Fatalf("expected output length <= %d, got %d", maxNativeCommandOutputBytes+256, len(largeOut))
	}
}

func TestNativeWorkspaceRunCommandTimeout(t *testing.T) {
	wsDir := t.TempDir()
	ws, err := NewNativeWorkspace(wsDir)
	if err != nil {
		t.Fatalf("NewNativeWorkspace: %v", err)
	}

	start := time.Now()
	out, err := ws.RunCommand("sleep 2; echo done", 80*time.Millisecond)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("RunCommand returned unexpected Go error: %v", err)
	}
	if !strings.HasPrefix(out, "exit error:") {
		t.Fatalf("expected exit error prefix on timeout, got %q", out)
	}
	if strings.Contains(out, "done") {
		t.Fatalf("expected timed-out command not to complete echo, got %q", out)
	}
	if elapsed >= 1*time.Second {
		t.Fatalf("expected RunCommand timeout to return promptly (<1s), took %v", elapsed)
	}
}

func TestArgHelpers(t *testing.T) {
	t.Run("argString", func(t *testing.T) {
		args := map[string]any{
			"str":   "hello",
			"empty": "",
			"num":   42,
			"bool":  true,
			"nil":   nil,
		}
		if got := argString(args, "str"); got != "hello" {
			t.Fatalf("argString(str) = %q, want %q", got, "hello")
		}
		if got := argString(args, "empty"); got != "" {
			t.Fatalf("argString(empty) = %q, want empty", got)
		}
		if got := argString(args, "missing"); got != "" {
			t.Fatalf("argString(missing) = %q, want empty", got)
		}
		if got := argString(args, "num"); got != "" {
			t.Fatalf("argString(num) = %q, want empty", got)
		}
		if got := argString(args, "bool"); got != "" {
			t.Fatalf("argString(bool) = %q, want empty", got)
		}
		if got := argString(args, "nil"); got != "" {
			t.Fatalf("argString(nil) = %q, want empty", got)
		}
		if got := argString(nil, "str"); got != "" {
			t.Fatalf("argString(nil map) = %q, want empty", got)
		}
	})

	t.Run("argInt", func(t *testing.T) {
		args := map[string]any{
			"float":       float64(7),
			"floatNeg":    float64(-3),
			"int":         12,
			"intNeg":      -5,
			"jsonNum":     json.Number("99"),
			"jsonNumNeg":  json.Number("-4"),
			"jsonFloat":   json.Number("3.14"),
			"jsonInvalid": json.Number("not-a-number"),
			"str":         "123",
			"bool":        true,
			"nil":         nil,
		}
		cases := []struct {
			key  string
			want int
		}{
			{"float", 7},
			{"floatNeg", -3},
			{"int", 12},
			{"intNeg", -5},
			{"jsonNum", 99},
			{"jsonNumNeg", -4},
			{"jsonFloat", 0},
			{"jsonInvalid", 0},
			{"str", 0},
			{"bool", 0},
			{"nil", 0},
			{"missing", 0},
		}
		for _, tc := range cases {
			if got := argInt(args, tc.key); got != tc.want {
				t.Fatalf("argInt(%q) = %d, want %d", tc.key, got, tc.want)
			}
		}
		if got := argInt(nil, "int"); got != 0 {
			t.Fatalf("argInt(nil map) = %d, want 0", got)
		}
	})

	t.Run("argBool", func(t *testing.T) {
		args := map[string]any{
			"trueVal":  true,
			"falseVal": false,
			"str":      "true",
			"num":      1,
			"nil":      nil,
		}
		if got := argBool(args, "trueVal"); !got {
			t.Fatalf("argBool(trueVal) = false, want true")
		}
		if got := argBool(args, "falseVal"); got {
			t.Fatalf("argBool(falseVal) = true, want false")
		}
		if got := argBool(args, "missing"); got {
			t.Fatalf("argBool(missing) = true, want false")
		}
		if got := argBool(args, "str"); got {
			t.Fatalf("argBool(str) = true, want false")
		}
		if got := argBool(args, "num"); got {
			t.Fatalf("argBool(num) = true, want false")
		}
		if got := argBool(args, "nil"); got {
			t.Fatalf("argBool(nil) = true, want false")
		}
		if got := argBool(nil, "trueVal"); got {
			t.Fatalf("argBool(nil map) = true, want false")
		}
	})
}

func TestNativeWorkspaceDispatch(t *testing.T) {
	wsDir := t.TempDir()
	ws, err := NewNativeWorkspace(wsDir)
	if err != nil {
		t.Fatalf("NewNativeWorkspace: %v", err)
	}

	// write_file
	out, isErr := ws.Dispatch("write_file", map[string]any{
		"path":    "sample.txt",
		"content": "alpha\nbeta\ngamma\nalpha\n",
	})
	if isErr || !strings.Contains(out, "Wrote sample.txt") {
		t.Fatalf("Dispatch(write_file) = (%q, %v), want success", out, isErr)
	}

	// read_file with float64, int, and json.Number line bounds
	for _, tc := range []struct {
		name      string
		startLine any
		endLine   any
	}{
		{"float64", float64(2), float64(3)},
		{"int", 2, 3},
		{"json.Number", json.Number("2"), json.Number("3")},
	} {
		t.Run("read_file_"+tc.name, func(t *testing.T) {
			out, isErr := ws.Dispatch("read_file", map[string]any{
				"path":      "sample.txt",
				"startLine": tc.startLine,
				"endLine":   tc.endLine,
			})
			if isErr {
				t.Fatalf("Dispatch(read_file %s) returned error: %s", tc.name, out)
			}
			if !strings.Contains(out, "Showing lines 2-3 of 4") || !strings.Contains(out, "2: beta") || !strings.Contains(out, "3: gamma") {
				t.Fatalf("unexpected Dispatch(read_file %s) output:\n%s", tc.name, out)
			}
		})
	}

	// read_file with wrong-type and non-integer json.Number bounds falls back to full file (0 -> defaults)
	out, isErr = ws.Dispatch("read_file", map[string]any{
		"path":      "sample.txt",
		"startLine": json.Number("bad"),
		"endLine":   "wrong-type",
	})
	if isErr || !strings.Contains(out, "Showing lines 1-4 of 4") {
		t.Fatalf("Dispatch(read_file fallback) = (%q, %v), want lines 1-4", out, isErr)
	}

	// grep with int, float64, and json.Number maxHits
	for _, tc := range []struct {
		name    string
		maxHits any
	}{
		{"float64", float64(1)},
		{"int", 1},
		{"json.Number", json.Number("1")},
	} {
		t.Run("grep_"+tc.name, func(t *testing.T) {
			out, isErr := ws.Dispatch("grep", map[string]any{
				"pattern": "alpha",
				"glob":    "*.txt",
				"maxHits": tc.maxHits,
			})
			if isErr {
				t.Fatalf("Dispatch(grep %s) returned error: %s", tc.name, out)
			}
			lines := strings.Split(strings.TrimSpace(out), "\n")
			if len(lines) != 1 || lines[0] != "sample.txt:1:alpha" {
				t.Fatalf("Dispatch(grep %s) = %q, want single match on line 1", tc.name, out)
			}
		})
	}

	// edit_file with wrong-type replaceAll behaves as false and rejects non-unique match
	out, isErr = ws.Dispatch("edit_file", map[string]any{
		"path":        "sample.txt",
		"target":      "alpha",
		"replacement": "ALPHA",
		"replaceAll":  "true",
	})
	if !isErr || !strings.Contains(out, "matched 2 times") {
		t.Fatalf("Dispatch(edit_file wrong-type replaceAll) = (%q, %v), want non-unique match error", out, isErr)
	}

	// edit_file with bool replaceAll=true replaces all occurrences
	out, isErr = ws.Dispatch("edit_file", map[string]any{
		"path":        "sample.txt",
		"target":      "alpha",
		"replacement": "ALPHA",
		"replaceAll":  true,
	})
	if isErr || !strings.Contains(out, "2 replacement(s)") {
		t.Fatalf("Dispatch(edit_file replaceAll=true) = (%q, %v), want 2 replacements", out, isErr)
	}

	// glob with nil args map does not panic and lists workspace files
	out, isErr = ws.Dispatch("glob", nil)
	if isErr || !strings.Contains(out, "sample.txt") {
		t.Fatalf("Dispatch(glob, nil) = (%q, %v), want sample.txt", out, isErr)
	}

	// run_command
	out, isErr = ws.Dispatch("run_command", map[string]any{
		"command": "printf 'ok'",
	})
	if isErr || out != "exit 0\nok" {
		t.Fatalf("Dispatch(run_command) = (%q, %v), want exit 0\\nok", out, isErr)
	}

	// unknown tool with nil args
	out, isErr = ws.Dispatch("no_such_tool", nil)
	if !isErr || !strings.Contains(out, "unknown native tool") {
		t.Fatalf("Dispatch(unknown, nil) = (%q, %v), want unknown tool error", out, isErr)
	}
}
