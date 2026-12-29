package safepath

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenDirNoFollowLstat(t *testing.T) {
	realWS, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(realWS, "sub")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	regFile := filepath.Join(realWS, "reg.txt")
	if err := os.WriteFile(regFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	missingPath := filepath.Join(realWS, "missing")

	t.Run("opens_real_directory", func(t *testing.T) {
		f, err := OpenDirNoFollowLstat(subDir)
		if err != nil {
			t.Fatalf("OpenDirNoFollowLstat(subDir): %v", err)
		}
		info, serr := f.Stat()
		_ = f.Close()
		if serr != nil || !info.IsDir() {
			t.Fatalf("expected directory handle, got info=%v err=%v", info, serr)
		}
	})

	t.Run("rejects_regular_file", func(t *testing.T) {
		f, err := OpenDirNoFollowLstat(regFile)
		if f != nil {
			_ = f.Close()
			t.Fatalf("OpenDirNoFollowLstat(regFile) unexpectedly succeeded")
		}
		if !IsNotDirectoryError(err) || IsDirSymlinkError(err) {
			t.Fatalf("OpenDirNoFollowLstat(regFile) = %v, want IsNotDirectoryError=true", err)
		}
		wantPrefix := "open dir " + regFile + ": not a directory"
		if err.Error() != wantPrefix {
			t.Fatalf("OpenDirNoFollowLstat(regFile) = %q, want %q", err.Error(), wantPrefix)
		}
	})

	t.Run("rejects_symlink", func(t *testing.T) {
		linkPath := filepath.Join(realWS, "dir_link")
		if err := os.Symlink(subDir, linkPath); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		f, err := OpenDirNoFollowLstat(linkPath)
		if f != nil {
			_ = f.Close()
			t.Fatalf("OpenDirNoFollowLstat(linkPath) unexpectedly succeeded")
		}
		if !IsDirSymlinkError(err) || IsNotDirectoryError(err) {
			t.Fatalf("OpenDirNoFollowLstat(linkPath) = %v, want IsDirSymlinkError=true", err)
		}
		wantPrefix := "open dir " + linkPath + ": refusing to follow symlink"
		if err.Error() != wantPrefix {
			t.Fatalf("OpenDirNoFollowLstat(linkPath) = %q, want %q", err.Error(), wantPrefix)
		}
	})

	t.Run("missing_returns_ErrNotExist", func(t *testing.T) {
		f, err := OpenDirNoFollowLstat(missingPath)
		if f != nil {
			_ = f.Close()
			t.Fatalf("OpenDirNoFollowLstat(missing) unexpectedly succeeded")
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("OpenDirNoFollowLstat(missing) = %v, want os.ErrNotExist", err)
		}
	})

	t.Run("post_open_IsDir_rejects_swapped_file_and_closes_handle", func(t *testing.T) {
		var opened *os.File
		f, err := openDirNoFollowLstat(subDir, func(_ string) (*os.File, error) {
			var openErr error
			opened, openErr = os.Open(regFile)
			return opened, openErr
		})
		if f != nil {
			_ = f.Close()
			t.Fatalf("openDirNoFollowLstat(swapped file) unexpectedly succeeded")
		}
		if !IsNotDirectoryError(err) {
			t.Fatalf("openDirNoFollowLstat(swapped file) = %v, want IsNotDirectoryError=true", err)
		}
		if !strings.Contains(err.Error(), "open dir "+subDir+": not a directory") {
			t.Fatalf("openDirNoFollowLstat(swapped file) = %q, want not a directory error", err.Error())
		}
		if opened == nil {
			t.Fatalf("expected openFn to have opened file")
		}
		if _, statErr := opened.Stat(); !errors.Is(statErr, os.ErrClosed) {
			_ = opened.Close()
			t.Fatalf("expected swapped handle to be closed, stat err=%v", statErr)
		}
	})

	t.Run("post_open_stat_error_returns_error", func(t *testing.T) {
		f, err := openDirNoFollowLstat(subDir, func(_ string) (*os.File, error) {
			rf, openErr := os.Open(regFile)
			if openErr != nil {
				return nil, openErr
			}
			_ = rf.Close()
			return rf, nil
		})
		if f != nil {
			_ = f.Close()
			t.Fatalf("openDirNoFollowLstat(closed handle) unexpectedly succeeded")
		}
		if err == nil {
			t.Fatalf("expected f.Stat() error on closed handle, got nil")
		}
	})

	t.Run("OpenDirNoFollow_cross_platform_smoke", func(t *testing.T) {
		f, err := OpenDirNoFollow(subDir)
		if err != nil {
			t.Fatalf("OpenDirNoFollow(subDir): %v", err)
		}
		_ = f.Close()

		if f, err := OpenDirNoFollow(regFile); f != nil {
			_ = f.Close()
			t.Fatalf("OpenDirNoFollow(regFile) unexpectedly succeeded")
		} else if !IsNotDirectoryError(err) {
			t.Fatalf("OpenDirNoFollow(regFile) = %v, want IsNotDirectoryError=true", err)
		}

		if f, err := OpenDirNoFollow(missingPath); f != nil {
			_ = f.Close()
			t.Fatalf("OpenDirNoFollow(missing) unexpectedly succeeded")
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("OpenDirNoFollow(missing) = %v, want os.ErrNotExist", err)
		}
	})
}
