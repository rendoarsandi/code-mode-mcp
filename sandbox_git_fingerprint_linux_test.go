//go:build linux && (amd64 || arm64 || riscv64 || ppc64 || ppc64le || s390x || 386 || arm)

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestGitValidationFingerprintVerifyZeroAllocs(t *testing.T) {
	ws := t.TempDir()
	gitDir := filepath.Join(ws, ".git")
	objectsDir := filepath.Join(gitDir, "objects")
	mustMkdirAll(t, objectsDir)

	now := time.Now()
	oldTime := now.Add(-30 * time.Second)
	age := func(p string) {
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatalf("chtimes %q: %v", p, err)
		}
	}

	cfgPath := filepath.Join(gitDir, "config")
	headPath := filepath.Join(gitDir, "HEAD")
	mustWriteFile(t, cfgPath, "[core]\n\trepositoryformatversion = 0\n")
	mustWriteFile(t, headPath, "ref: refs/heads/main\n")
	age(cfgPath)
	age(headPath)

	for i := range 256 {
		d := filepath.Join(objectsDir, fmt.Sprintf("%02x", i))
		mustMkdirAll(t, d)
		age(d)
	}
	age(objectsDir)
	age(gitDir)
	age(ws)

	fp := newGitValidationFingerprint(512)
	fp.recordLstat(ws)
	fp.recordLstat(gitDir)
	fp.recordLstat(cfgPath)
	fp.recordLstat(headPath)
	fp.recordLstat(objectsDir)
	for i := range 256 {
		fp.recordLstat(filepath.Join(objectsDir, fmt.Sprintf("%02x", i)))
	}
	fp.recordAbsent(filepath.Join(objectsDir, "info", "alternates"))
	fp.finalize()

	if !fp.verify(now, gitValidationTimestampGuardWindow) {
		t.Fatalf("expected fingerprint verification to succeed")
	}

	allocs := testing.AllocsPerRun(20, func() {
		if !fp.verify(now, gitValidationTimestampGuardWindow) {
			t.Fatalf("unexpected verification failure")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op in verifyFast, got %.2f", allocs)
	}
}

func TestGitValidationFingerprintParentDevInoTOCTOU(t *testing.T) {
	ws := t.TempDir()
	parent := filepath.Join(ws, "dir")
	mustMkdirAll(t, parent)
	f1 := filepath.Join(parent, "a")
	f2 := filepath.Join(parent, "b")
	mustWriteFile(t, f1, "a\n")
	mustWriteFile(t, f2, "b\n")

	now := time.Now()
	oldTime := now.Add(-30 * time.Second)
	for _, p := range []string{f1, f2, parent} {
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatalf("chtimes %q: %v", p, err)
		}
	}

	fp := newGitValidationFingerprint(16)
	fp.recordLstat(parent)
	fp.recordLstat(f1)
	fp.recordLstat(f2)
	fp.finalize()

	if len(fp.dirGroups) != 1 || !fp.dirGroups[0].hasParentDevIno {
		t.Fatalf("expected 1 dirGroup with hasParentDevIno=true, got %+v", fp.dirGroups)
	}
	if !fp.verifyFast(now, gitValidationTimestampGuardWindow) {
		t.Fatalf("expected initial verifyFast to pass")
	}

	// Simulate TOCTOU directory swap where the opened dirfd has a different
	// inode than recorded (isolate the fstat(fd) check by clearing directEntries).
	fp.directEntries = nil
	fp.dirGroups[0].parentIno++
	if fp.verifyFast(now, gitValidationTimestampGuardWindow) {
		t.Fatalf("expected verifyFast to reject mismatched parent dirfd inode")
	}
}

func TestGitValidationFingerprintParentELOOP(t *testing.T) {
	ws := t.TempDir()
	parent := filepath.Join(ws, "dir")
	mustMkdirAll(t, parent)
	f1 := filepath.Join(parent, "a")
	f2 := filepath.Join(parent, "b")
	mustWriteFile(t, f1, "a\n")
	mustWriteFile(t, f2, "b\n")

	now := time.Now()
	oldTime := now.Add(-30 * time.Second)
	for _, p := range []string{f1, f2, parent} {
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatalf("chtimes %q: %v", p, err)
		}
	}

	// Record only children (not parent itself) to verify O_NOFOLLOW on parent open.
	fp := newGitValidationFingerprint(16)
	fp.recordLstat(f1)
	fp.recordLstat(f2)
	fp.finalize()

	if !fp.verifyFast(now, gitValidationTimestampGuardWindow) {
		t.Fatalf("expected initial verifyFast to pass")
	}

	moved := filepath.Join(ws, "moved-dir")
	if err := os.Rename(parent, moved); err != nil {
		t.Fatalf("rename parent: %v", err)
	}
	mustSymlink(t, moved, parent)

	if fp.verifyFast(now, gitValidationTimestampGuardWindow) {
		t.Fatalf("expected verifyFast to reject symlinked parent directory via O_NOFOLLOW/ELOOP")
	}
}

func TestGitValidationFingerprintVerifyFastManyDirsNoEMFILE(t *testing.T) {
	const numDirs = 1050
	ws := t.TempDir()
	now := time.Now()
	oldTime := now.Add(-30 * time.Second)
	age := func(p string) {
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatalf("chtimes %q: %v", p, err)
		}
	}

	prevProcs := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(prevProcs)
	fp := newGitValidationFingerprint(4096)
	for i := range numDirs {
		d := filepath.Join(ws, fmt.Sprintf("d%04d", i))
		mustMkdirAll(t, d)
		f1 := filepath.Join(d, "a")
		f2 := filepath.Join(d, "b")
		mustWriteFile(t, f1, "a\n")
		mustWriteFile(t, f2, "b\n")
		age(f1)
		age(f2)
		age(d)
		fp.recordLstat(f1)
		fp.recordLstat(f2)
	}
	fp.finalize()

	if len(fp.dirGroups) != numDirs {
		t.Fatalf("expected %d dirGroups, got %d", numDirs, len(fp.dirGroups))
	}
	if !fp.verifyPortable(now, gitValidationTimestampGuardWindow) {
		t.Fatalf("expected verifyPortable to pass")
	}
	if !fp.verifyFast(now, gitValidationTimestampGuardWindow) {
		t.Fatalf("expected verifyFast to pass across %d dirGroups", numDirs)
	}
}
