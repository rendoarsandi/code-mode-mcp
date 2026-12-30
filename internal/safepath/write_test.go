package safepath

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteRegularFileContained(t *testing.T) {
	base := t.TempDir()
	wsDir := filepath.Join(base, "ws")
	outsideDir := filepath.Join(base, "outside")
	for _, d := range []string{wsDir, outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	realWS, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}

	canaryPath := filepath.Join(outsideDir, "canary.txt")
	const origCanary = "ORIGINAL_CANARY_CONTENT"
	if err := os.WriteFile(canaryPath, []byte(origCanary), 0o644); err != nil {
		t.Fatal(err)
	}

	root, err := OpenRoot(realWS)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer root.Close()

	t.Run("writes new and overwrites existing regular file", func(t *testing.T) {
		target := filepath.Join(realWS, "hello.txt")
		created, err := root.WriteRegularFile(target, []byte("first version"), 0o644)
		if err != nil {
			t.Fatalf("WriteRegularFile(new): %v", err)
		}
		if created {
			t.Fatalf("expected createdParents=false for root-level file")
		}
		got, err := os.ReadFile(target)
		if err != nil || string(got) != "first version" {
			t.Fatalf("got %q err=%v", string(got), err)
		}

		// Overwrite with shorter content to verify truncation works.
		created, err = root.WriteRegularFile(target, []byte("short"), 0o644)
		if err != nil {
			t.Fatalf("WriteRegularFile(overwrite): %v", err)
		}
		if created {
			t.Fatalf("expected createdParents=false on overwrite")
		}
		got, err = os.ReadFile(target)
		if err != nil || string(got) != "short" {
			t.Fatalf("got %q err=%v, want %q", string(got), err, "short")
		}
	})

	t.Run("creates nested missing parent directories safely", func(t *testing.T) {
		target := filepath.Join(realWS, "a", "b", "c", "nested.txt")
		created, err := root.WriteRegularFile(target, []byte("nested"), 0o644)
		if err != nil {
			t.Fatalf("WriteRegularFile(nested): %v", err)
		}
		if !created {
			t.Fatalf("expected createdParents=true when creating missing dirs")
		}
		got, err := os.ReadFile(target)
		if err != nil || string(got) != "nested" {
			t.Fatalf("got %q err=%v", string(got), err)
		}
	})

	t.Run("rejects leaf symlink without modifying target", func(t *testing.T) {
		linkPath := filepath.Join(realWS, "leaf_link.txt")
		if err := os.Symlink(canaryPath, linkPath); err != nil {
			t.Fatal(err)
		}
		_, err := root.WriteRegularFile(linkPath, []byte("OVERWRITTEN"), 0o644)
		if err == nil {
			t.Fatalf("expected error writing to leaf symlink, got nil")
		}
		got, rerr := os.ReadFile(canaryPath)
		if rerr != nil || string(got) != origCanary {
			t.Fatalf("canary modified! got %q err=%v", string(got), rerr)
		}
	})

	t.Run("rejects parent directory symlink without modifying target", func(t *testing.T) {
		linkDir := filepath.Join(realWS, "dir_link")
		if err := os.Symlink(outsideDir, linkDir); err != nil {
			t.Fatal(err)
		}
		_, err := root.WriteRegularFile(filepath.Join(linkDir, "canary.txt"), []byte("OVERWRITTEN"), 0o644)
		if err == nil {
			t.Fatalf("expected error writing through parent dir symlink, got nil")
		}
		got, rerr := os.ReadFile(canaryPath)
		if rerr != nil || string(got) != origCanary {
			t.Fatalf("canary modified! got %q err=%v", string(got), rerr)
		}
	})

	t.Run("rejects path escaping root", func(t *testing.T) {
		_, err := root.WriteRegularFile(canaryPath, []byte("OVERWRITTEN"), 0o644)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escapes workspace root error, got %v", err)
		}
		got, rerr := os.ReadFile(canaryPath)
		if rerr != nil || string(got) != origCanary {
			t.Fatalf("canary modified! got %q err=%v", string(got), rerr)
		}
	})
	t.Run("rejects directory target", func(t *testing.T) {
		subDir := filepath.Join(realWS, "sub")
		if err := os.Mkdir(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := root.WriteRegularFile(subDir, []byte("x"), 0o644)
		if err == nil || !strings.Contains(err.Error(), "is a directory") {
			t.Fatalf("expected is a directory error, got %v", err)
		}
	})

	t.Run("RemoveFile removes regular file and rejects parent symlink", func(t *testing.T) {
		target := filepath.Join(realWS, "to_remove.txt")
		if _, err := root.WriteRegularFile(target, []byte("bye"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := root.RemoveFile(target); err != nil {
			t.Fatalf("RemoveFile: %v", err)
		}
		if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected file removed, stat err=%v", err)
		}
		// Removing non-existent returns os.ErrNotExist.
		if err := root.RemoveFile(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected os.ErrNotExist on second remove, got %v", err)
		}
		// Parent symlink cannot delete outside file.
		linkDir := filepath.Join(realWS, "dir_link")
		if err := root.RemoveFile(filepath.Join(linkDir, "canary.txt")); err == nil {
			t.Fatalf("expected error removing through parent symlink")
		}
		if _, err := os.Stat(canaryPath); err != nil {
			t.Fatalf("outside canary was removed! err=%v", err)
		}
	})
}

func TestWriteCommonHelpers(t *testing.T) {
	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("Root.Path handles nil and non-nil root", func(t *testing.T) {
		var nilRoot *Root
		if got := nilRoot.Path(); got != "" {
			t.Fatalf("nilRoot.Path() = %q, want empty", got)
		}
		root, err := OpenRoot(realBase)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer root.Close()
		if got := root.Path(); got != realBase {
			t.Fatalf("root.Path() = %q, want %q", got, realBase)
		}
	})

	t.Run("WriteRegularFileContained and RemoveFileContained round-trip", func(t *testing.T) {
		target := filepath.Join(realBase, "sub", "wrapped.txt")
		created, err := WriteRegularFileContained(realBase, target, []byte("hello"), 0o644)
		if err != nil {
			t.Fatalf("WriteRegularFileContained: %v", err)
		}
		if !created {
			t.Fatalf("expected createdParents=true")
		}
		got, err := os.ReadFile(target)
		if err != nil || string(got) != "hello" {
			t.Fatalf("got %q err=%v, want %q", string(got), err, "hello")
		}
		if err := RemoveFileContained(realBase, target); err != nil {
			t.Fatalf("RemoveFileContained: %v", err)
		}
		if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected file removed, stat err=%v", err)
		}
	})

	t.Run("containedRelPath and splitRelParentLeaf validate without allocating", func(t *testing.T) {
		nested := filepath.Join(realBase, "a", "b", "c.txt")
		rel, err := containedRelPath(realBase, nested)
		if err != nil {
			t.Fatalf("containedRelPath: %v", err)
		}
		wantRel := filepath.Join("a", "b", "c.txt")
		if rel != wantRel {
			t.Fatalf("containedRelPath = %q, want %q", rel, wantRel)
		}
		parentRel, leaf := splitRelParentLeaf(rel)
		if parentRel != filepath.Join("a", "b") || leaf != "c.txt" {
			t.Fatalf("splitRelParentLeaf(%q) = (%q, %q)", rel, parentRel, leaf)
		}
		rootParent, rootLeaf := splitRelParentLeaf("leaf.txt")
		if rootParent != "" || rootLeaf != "leaf.txt" {
			t.Fatalf("splitRelParentLeaf(root leaf) = (%q, %q)", rootParent, rootLeaf)
		}
		if _, err := containedRelPath(realBase, realBase); err == nil || !strings.Contains(err.Error(), "is a directory") {
			t.Fatalf("expected is a directory error for root target, got %v", err)
		}
		if _, err := containedRelPath(realBase, filepath.Dir(realBase)); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escapes workspace root error, got %v", err)
		}
		if filepath.Separator == '/' {
			allocs := testing.AllocsPerRun(100, func() {
				r, err := containedRelPath(realBase, nested)
				if err != nil || r == "" {
					t.Fatalf("unexpected error: %v", err)
				}
				_, _ = splitRelParentLeaf(r)
			})
			if allocs != 0 {
				t.Fatalf("containedRelPath + splitRelParentLeaf allocated %.1f times/op, want 0", allocs)
			}
		}
	})

	t.Run("splitContainedPath validates containment and root directory target", func(t *testing.T) {
		dirs, leaf, err := splitContainedPath(realBase, filepath.Join(realBase, "a", "b", "c.txt"))
		if err != nil {
			t.Fatalf("splitContainedPath: %v", err)
		}
		if len(dirs) != 2 || dirs[0] != "a" || dirs[1] != "b" || leaf != "c.txt" {
			t.Fatalf("got dirs=%v leaf=%q", dirs, leaf)
		}
		if _, _, err := splitContainedPath(realBase, realBase); err == nil || !strings.Contains(err.Error(), "is a directory") {
			t.Fatalf("expected is a directory error for root target, got %v", err)
		}
		if _, _, err := splitContainedPath(realBase, filepath.Dir(realBase)); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected escapes workspace root error, got %v", err)
		}
	})

	t.Run("writeOpenedRegularFile rejects directory and truncates regular file", func(t *testing.T) {
		subDir := filepath.Join(realBase, "dir_target")
		if err := os.Mkdir(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		dirFile, err := os.Open(subDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeOpenedRegularFile(dirFile, subDir, []byte("x")); err == nil || !strings.Contains(err.Error(), "is a directory") {
			t.Fatalf("expected is a directory error, got %v", err)
		}

		regPath := filepath.Join(realBase, "reg_target.txt")
		if err := os.WriteFile(regPath, []byte("longer initial content"), 0o644); err != nil {
			t.Fatal(err)
		}
		regFile, err := os.OpenFile(regPath, os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeOpenedRegularFile(regFile, regPath, []byte("ok")); err != nil {
			t.Fatalf("writeOpenedRegularFile(regular): %v", err)
		}
		got, err := os.ReadFile(regPath)
		if err != nil || string(got) != "ok" {
			t.Fatalf("got %q err=%v, want %q", string(got), err, "ok")
		}
	})

	t.Run("IsWriteAfterTruncate distinguishes pre- and post-truncation errors", func(t *testing.T) {
		subDir := filepath.Join(realBase, "dir_pre_trunc")
		if err := os.Mkdir(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		dirFile, err := os.Open(subDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeOpenedRegularFile(dirFile, subDir, []byte("x")); err == nil || IsWriteAfterTruncate(err) {
			t.Fatalf("expected non-post-truncate error for directory, got %v (afterTruncate=%v)", err, IsWriteAfterTruncate(err))
		}

		// Writing to a read-only fd fails before truncation (f.Truncate fails with EINVAL/EBADF).
		roPath := filepath.Join(realBase, "ro_trunc_test.txt")
		if err := os.WriteFile(roPath, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		roFile, err := os.Open(roPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeOpenedRegularFile(roFile, roPath, []byte("fail")); err == nil || IsWriteAfterTruncate(err) {
			t.Fatalf("expected non-post-truncate error for read-only fd, got %v (afterTruncate=%v)", err, IsWriteAfterTruncate(err))
		}

		// Post-truncation wrapped errors preserve Unwrap and report IsWriteAfterTruncate == true.
		baseErr := errors.New("simulated short write")
		wrapped := WrapPostTruncateWriteError(baseErr)
		if !IsWriteAfterTruncate(wrapped) {
			t.Fatalf("expected IsWriteAfterTruncate(wrapped) == true")
		}
		if !errors.Is(wrapped, baseErr) {
			t.Fatalf("expected errors.Is(wrapped, baseErr) == true")
		}
		if WrapPostTruncateWriteError(nil) != nil {
			t.Fatalf("expected WrapPostTruncateWriteError(nil) == nil")
		}
	})

}

func TestRootVerifyIdentity(t *testing.T) {
	var nilRoot *Root
	if nilRoot.VerifyIdentity() {
		t.Fatalf("expected nil Root.VerifyIdentity() == false")
	}

	base := t.TempDir()
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	t.Run("unchanged and closed", func(t *testing.T) {
		dir := filepath.Join(realBase, "unchanged")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		root, err := OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		if !root.VerifyIdentity() {
			t.Fatalf("expected VerifyIdentity() == true for unchanged directory")
		}
		if err := root.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if root.VerifyIdentity() {
			t.Fatalf("expected VerifyIdentity() == false after Close()")
		}
	})

	t.Run("replaced directory", func(t *testing.T) {
		dir := filepath.Join(realBase, "replaced")
		moved := filepath.Join(realBase, "replaced_moved")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		root, err := OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer root.Close()

		if err := os.Rename(dir, moved); err != nil {
			t.Fatal(err)
		}
		if root.VerifyIdentity() {
			t.Fatalf("expected VerifyIdentity() == false when directory is missing")
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if root.VerifyIdentity() {
			t.Fatalf("expected VerifyIdentity() == false when directory is replaced by a new directory")
		}
	})

	t.Run("replaced by symlink to original directory", func(t *testing.T) {
		dir := filepath.Join(realBase, "symtarget")
		moved := filepath.Join(realBase, "symtarget_moved")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		root, err := OpenRoot(dir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer root.Close()

		if err := os.Rename(dir, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, dir); err != nil {
			t.Fatal(err)
		}
		if root.VerifyIdentity() {
			t.Fatalf("expected VerifyIdentity() == false when root path becomes a symlink")
		}
	})
}

func TestRootClosedRejectsAllIO(t *testing.T) {
	realWS, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(realWS, "file.txt")
	if err := os.WriteFile(filePath, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(realWS, "sub")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	root, err := OpenRoot(realWS)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	if err := root.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	checkClosedErr := func(op string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s on closed root succeeded, want root directory is closed", op)
		}
		if !strings.Contains(err.Error(), "root directory is closed") {
			t.Fatalf("%s on closed root err = %v, want substring %q", op, err, "root directory is closed")
		}
	}

	_, err = root.WriteRegularFile(filePath, []byte("overwritten"), 0o644)
	checkClosedErr("WriteRegularFile", err)

	err = root.RemoveFile(filePath)
	checkClosedErr("RemoveFile", err)

	if f, _, rerr := root.OpenRegularFileReadOnly(filePath); f != nil {
		_ = f.Close()
		t.Fatalf("OpenRegularFileReadOnly on closed root returned non-nil file")
	} else {
		checkClosedErr("OpenRegularFileReadOnly", rerr)
	}

	if rf, rerr := root.OpenRegularFileRaw(filePath); rf != nil {
		_ = rf.Close()
		t.Fatalf("OpenRegularFileRaw on closed root returned non-nil file")
	} else {
		checkClosedErr("OpenRegularFileRaw", rerr)
	}

	if df, derr := root.OpenDirReadOnly(subDir); df != nil {
		_ = df.Close()
		t.Fatalf("OpenDirReadOnly on closed root returned non-nil dir")
	} else {
		checkClosedErr("OpenDirReadOnly", derr)
	}

	_, err = root.Lstat(filePath)
	checkClosedErr("Lstat", err)

	// Verify file was neither modified nor deleted.
	got, err := os.ReadFile(filePath)
	if err != nil || string(got) != "original" {
		t.Fatalf("file after closed-root ops = %q err=%v, want %q", string(got), err, "original")
	}
}

func TestRootRemoveFileRejectsDirectories(t *testing.T) {
	realWS, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	emptyDir := filepath.Join(realWS, "empty_dir")
	if err := os.Mkdir(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nonEmptyDir := filepath.Join(realWS, "nonempty_dir")
	if err := os.Mkdir(nonEmptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	childFile := filepath.Join(nonEmptyDir, "child.txt")
	if err := os.WriteFile(childFile, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	root, err := OpenRoot(realWS)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer root.Close()

	if err := root.RemoveFile(emptyDir); err == nil {
		t.Fatalf("RemoveFile(emptyDir) succeeded, want directory rejection error")
	}
	if fi, err := os.Lstat(emptyDir); err != nil || !fi.IsDir() {
		t.Fatalf("emptyDir was modified or removed: fi=%v err=%v", fi, err)
	}

	if err := root.RemoveFile(nonEmptyDir); err == nil {
		t.Fatalf("RemoveFile(nonEmptyDir) succeeded, want directory rejection error")
	}
	if _, err := os.Lstat(childFile); err != nil {
		t.Fatalf("childFile inside nonEmptyDir missing: %v", err)
	}
}

func TestRootOpenDirReadOnly(t *testing.T) {
	base := t.TempDir()
	wsDir := filepath.Join(base, "ws")
	outsideDir := filepath.Join(base, "outside")
	outsideChild := filepath.Join(outsideDir, "child")
	for _, d := range []string{wsDir, outsideChild} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	realWS, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(realWS, "sub")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	regFile := filepath.Join(realWS, "regular.txt")
	if err := os.WriteFile(regFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirLink := filepath.Join(realWS, "dir_link")
	if err := os.Symlink(outsideDir, dirLink); err != nil {
		t.Fatal(err)
	}
	nestedLink := filepath.Join(subDir, "nested_link")
	if err := os.Symlink(outsideDir, nestedLink); err != nil {
		t.Fatal(err)
	}

	root, err := OpenRoot(realWS)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer root.Close()

	t.Run("opens root and nested directory", func(t *testing.T) {
		for _, target := range []string{realWS, subDir} {
			df, err := root.OpenDirReadOnly(target)
			if err != nil {
				t.Fatalf("OpenDirReadOnly(%q): %v", target, err)
			}
			_ = df.Close()
		}
	})

	t.Run("rejects leaf symlink", func(t *testing.T) {
		for _, target := range []string{dirLink, dirLink + string(filepath.Separator), nestedLink} {
			df, err := root.OpenDirReadOnly(target)
			if df != nil {
				_ = df.Close()
				t.Fatalf("OpenDirReadOnly(%q) returned non-nil dir", target)
			}
			if err == nil {
				t.Fatalf("OpenDirReadOnly(%q) unexpectedly succeeded", target)
			}
			if strings.Contains(err.Error(), "parent ") {
				t.Fatalf("OpenDirReadOnly(%q) returned misleading parent error: %v", target, err)
			}
		}
	})

	t.Run("rejects regular file", func(t *testing.T) {
		df, err := root.OpenDirReadOnly(regFile)
		if df != nil {
			_ = df.Close()
			t.Fatalf("OpenDirReadOnly(regFile) returned non-nil dir")
		}
		if err == nil {
			t.Fatalf("OpenDirReadOnly(regFile) unexpectedly succeeded")
		}
		if !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("OpenDirReadOnly(regFile) err = %v, want substring %q", err, "not a directory")
		}
		if strings.Contains(err.Error(), "parent ") {
			t.Fatalf("OpenDirReadOnly(regFile) returned misleading parent error: %v", err)
		}
	})

	t.Run("rejects path through parent symlink", func(t *testing.T) {
		target := filepath.Join(dirLink, "child")
		df, err := root.OpenDirReadOnly(target)
		if df != nil {
			_ = df.Close()
			t.Fatalf("OpenDirReadOnly(%q) returned non-nil dir", target)
		}
		if err == nil {
			t.Fatalf("OpenDirReadOnly(%q) unexpectedly succeeded", target)
		}
		if !IsDirSymlinkError(err) || IsNotDirectoryError(err) {
			t.Fatalf("OpenDirReadOnly(%q) err = %v, want IsDirSymlinkError=true and IsNotDirectoryError=false", target, err)
		}
		wantPrefix := "open dir " + target + ": refusing to follow symlink"
		if !strings.HasPrefix(err.Error(), wantPrefix) {
			t.Fatalf("OpenDirReadOnly(%q) err = %q, want prefix %q", target, err.Error(), wantPrefix)
		}
	})

	t.Run("rejects path through regular file parent", func(t *testing.T) {
		target := filepath.Join(regFile, "child")
		df, err := root.OpenDirReadOnly(target)
		if df != nil {
			_ = df.Close()
			t.Fatalf("OpenDirReadOnly(%q) returned non-nil dir", target)
		}
		if err == nil {
			t.Fatalf("OpenDirReadOnly(%q) unexpectedly succeeded", target)
		}
		if !IsNotDirectoryError(err) || IsDirSymlinkError(err) {
			t.Fatalf("OpenDirReadOnly(%q) err = %v, want IsNotDirectoryError=true and IsDirSymlinkError=false", target, err)
		}
		wantPrefix := "open dir " + target + ": not a directory"
		if !strings.HasPrefix(err.Error(), wantPrefix) {
			t.Fatalf("OpenDirReadOnly(%q) err = %q, want prefix %q", target, err.Error(), wantPrefix)
		}
	})
}
