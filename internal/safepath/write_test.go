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

func TestStatRegularFileSizeContained(t *testing.T) {
	base := t.TempDir()
	wsDir := filepath.Join(base, "ws")
	outsideDir := filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(wsDir, "sub"), outsideDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	realWS, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}

	canaryPath := filepath.Join(outsideDir, "canary.txt")
	if err := os.WriteFile(canaryPath, []byte("OUTSIDE"), 0o644); err != nil {
		t.Fatal(err)
	}
	rootFile := filepath.Join(realWS, "root.txt")
	if err := os.WriteFile(rootFile, []byte("123456"), 0o644); err != nil {
		t.Fatal(err)
	}
	nestedFile := filepath.Join(realWS, "sub", "nested.txt")
	if err := os.WriteFile(nestedFile, []byte("1234567890"), 0o644); err != nil {
		t.Fatal(err)
	}
	leafLink := filepath.Join(realWS, "leaf_link.txt")
	if err := os.Symlink(canaryPath, leafLink); err != nil {
		t.Fatal(err)
	}
	dirLink := filepath.Join(realWS, "dir_link")
	if err := os.Symlink(outsideDir, dirLink); err != nil {
		t.Fatal(err)
	}

	if sz, err := StatRegularFileSizeContained(realWS, rootFile); err != nil || sz != 6 {
		t.Fatalf("StatRegularFileSizeContained(rootFile) = (%d, %v), want (6, nil)", sz, err)
	}
	if sz, err := StatRegularFileSizeContained(realWS, nestedFile); err != nil || sz != 10 {
		t.Fatalf("StatRegularFileSizeContained(nestedFile) = (%d, %v), want (10, nil)", sz, err)
	}
	if _, err := StatRegularFileSizeContained(realWS, filepath.Join(realWS, "missing.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("StatRegularFileSizeContained(missing) = %v, want os.ErrNotExist", err)
	}
	if _, err := StatRegularFileSizeContained(realWS, filepath.Join(realWS, "sub")); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("StatRegularFileSizeContained(sub dir) = %v, want is a directory", err)
	}
	if _, err := StatRegularFileSizeContained(realWS, realWS); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("StatRegularFileSizeContained(root dir) = %v, want is a directory", err)
	}
	if _, err := StatRegularFileSizeContained(realWS, leafLink); err == nil || !strings.Contains(err.Error(), "refusing to follow symlink") {
		t.Fatalf("StatRegularFileSizeContained(leafLink) = %v, want refusing to follow symlink", err)
	}
	if _, err := StatRegularFileSizeContained(realWS, filepath.Join(dirLink, "canary.txt")); err == nil {
		t.Fatalf("StatRegularFileSizeContained(dirLink/canary.txt) unexpectedly succeeded")
	}
	if _, err := StatRegularFileSizeContained(realWS, canaryPath); err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
		t.Fatalf("StatRegularFileSizeContained(outside) = %v, want escapes workspace root", err)
	}

	var nilRoot *Root
	if _, err := nilRoot.StatRegularFileSize(rootFile); err == nil {
		t.Fatalf("expected error on nil Root")
	}
	var nilCache *RegularFileStatCache
	if _, err := nilCache.StatRegularFileSize(rootFile); err == nil {
		t.Fatalf("expected error on nil RegularFileStatCache")
	}
	if err := nilCache.Close(); err != nil {
		t.Fatalf("nilCache.Close() = %v, want nil", err)
	}

	root, err := OpenRoot(realWS)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer root.Close()
	cache := root.NewRegularFileStatCache()
	defer cache.Close()
	if sz, err := cache.StatRegularFileSize(nestedFile); err != nil || sz != 10 {
		t.Fatalf("cache.StatRegularFileSize(nestedFile) = (%d, %v), want (10, nil)", sz, err)
	}
}
