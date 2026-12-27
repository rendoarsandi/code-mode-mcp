package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"code-mode-mcp/internal/safepath"
)

func TestCommitStagedParallelMultiFileAndDirCacheInvalidation(t *testing.T) {
	wsDir := t.TempDir()
	realWS, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}

	// Seed 6 existing files and stage 6 additional new files in new nested directories (> 4 total).
	const existingCount = 6
	const newCount = 6
	for i := range existingCount {
		mustWriteFile(t, filepath.Join(realWS, fmt.Sprintf("exist_%02d.txt", i)), fmt.Sprintf("orig-%d\n", i))
	}

	sb := newTestAtomicSandbox(t, realWS)
	// Ensure no hooks are set so the parallel path is exercised.
	if sb.writeResolvedHook != nil || sb.preBatchDiskReadHook != nil || sb.resolveHook != nil {
		t.Fatalf("expected nil hooks for parallel commit test")
	}

	for i := range existingCount {
		rel := fmt.Sprintf("exist_%02d.txt", i)
		abs, r, err := sb.resolvePath(rel)
		if err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(abs, r, []byte(fmt.Sprintf("updated-%d\n", i)), nil, false); err != nil {
			t.Fatal(err)
		}
	}
	for i := range newCount {
		rel := fmt.Sprintf("nested_%02d/sub/new_%02d.txt", i, i)
		abs, r, err := sb.resolvePath(rel)
		if err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(abs, r, []byte(fmt.Sprintf("created-%d\n", i)), nil, false); err != nil {
			t.Fatal(err)
		}
	}

	if err := sb.commitStaged(); err != nil {
		t.Fatalf("parallel commitStaged failed: %v", err)
	}
	if len(sb.staged) != 0 || len(sb.stagedOrder) != 0 {
		t.Fatalf("expected staged maps cleared after commit, got staged=%d order=%d", len(sb.staged), len(sb.stagedOrder))
	}

	for i := range existingCount {
		p := filepath.Join(realWS, fmt.Sprintf("exist_%02d.txt", i))
		got, err := os.ReadFile(p)
		want := fmt.Sprintf("updated-%d\n", i)
		if err != nil || string(got) != want {
			t.Fatalf("%s: got %q err=%v, want %q", p, string(got), err, want)
		}
		if !sb.committedOnDisk[p] {
			t.Fatalf("expected committedOnDisk[%s] == true", p)
		}
		if string(sb.committedData[p]) != want {
			t.Fatalf("expected committedData[%s] == %q, got %q", p, want, string(sb.committedData[p]))
		}
	}
	for i := range newCount {
		p := filepath.Join(realWS, fmt.Sprintf("nested_%02d", i), "sub", fmt.Sprintf("new_%02d.txt", i))
		got, err := os.ReadFile(p)
		want := fmt.Sprintf("created-%d\n", i)
		if err != nil || string(got) != want {
			t.Fatalf("%s: got %q err=%v, want %q", p, string(got), err, want)
		}
		if !sb.committedOnDisk[p] {
			t.Fatalf("expected committedOnDisk[%s] == true", p)
		}
	}
}

func TestCommitStagedParallelMidBatchFailureLowestIndexAndRollback(t *testing.T) {
	wsDir := t.TempDir()
	realWS, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}

	// Create 10 files (mix of existing and new); indices 3 and 7 will be swapped to directories
	// after staging so pre-flight resolvePath succeeds and parallel disk writes fail on both.
	const total = 10
	paths := make([]string, total)
	for i := range total {
		paths[i] = filepath.Join(realWS, fmt.Sprintf("f_%02d.txt", i))
		if i%2 == 0 {
			mustWriteFile(t, paths[i], fmt.Sprintf("orig-%d\n", i))
		}
	}

	sb := newTestAtomicSandbox(t, realWS)
	for i := range total {
		rel := fmt.Sprintf("f_%02d.txt", i)
		abs, r, err := sb.resolvePath(rel)
		if err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(abs, r, []byte(fmt.Sprintf("new-%d\n", i)), nil, false); err != nil {
			t.Fatal(err)
		}
	}

	// Replace f_03.txt and f_07.txt with directories before commitStaged runs.
	if err := os.Mkdir(paths[3], 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(paths[7], 0o755); err != nil {
		t.Fatal(err)
	}

	err = sb.commitStaged()
	if err == nil {
		t.Fatalf("expected parallel commitStaged to fail when targets are directories")
	}
	if isCommitRollbackFailed(err) || sb.rollbackFailed {
		t.Fatalf("expected clean rollback, got err=%v rollbackFailed=%v", err, sb.rollbackFailed)
	}
	if !strings.Contains(err.Error(), "f_03.txt") {
		t.Fatalf("expected lowest-index error for f_03.txt, got: %v", err)
	}

	// All existing files must be restored to original content, and all newly created files removed.
	for i := range total {
		if i == 3 || i == 7 {
			continue
		}
		if i%2 == 0 {
			got, rerr := os.ReadFile(paths[i])
			want := fmt.Sprintf("orig-%d\n", i)
			if rerr != nil || string(got) != want {
				t.Fatalf("f_%02d.txt not rolled back: got %q err=%v, want %q", i, string(got), rerr, want)
			}
		} else {
			if _, serr := os.Stat(paths[i]); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("new file f_%02d.txt should be removed on rollback, stat err=%v", i, serr)
			}
		}
		if sb.committedOnDisk[paths[i]] {
			t.Fatalf("committedOnDisk[f_%02d.txt] should be false after rollback", i)
		}
	}
}

func TestRollbackCommitOutcomesDeterministicReverseOrderAndPostTruncate(t *testing.T) {
	wsDir := t.TempDir()
	realWS, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}

	const total = 8
	entries := make([]stagedCommitEntry, total)
	for i := range total {
		rel := fmt.Sprintf("item_%02d.txt", i)
		abs := filepath.Join(realWS, rel)
		origData := []byte(fmt.Sprintf("orig-%d\n", i))
		mustWriteFile(t, abs, fmt.Sprintf("dirty-%d\n", i))
		entries[i] = stagedCommitEntry{
			origAbs:     abs,
			resolvedAbs: abs,
			resolvedRel: rel,
			data:        []byte(fmt.Sprintf("dirty-%d\n", i)),
			pre: preBatchFileState{
				existed:  true,
				readable: true,
				data:     origData,
			},
		}
	}

	outcomes := []stagedWriteOutcome{
		{attempted: true, succeeded: true},                                                       // 0: rollback
		{attempted: false},                                                                       // 1: skip
		{attempted: true, succeeded: true},                                                       // 2: rollback
		{attempted: true, err: errors.New("pre-truncate failure")},                               // 3: skip
		{attempted: true, err: safepath.WrapPostTruncateWriteError(errors.New("write failure"))}, // 4: rollback (post-truncate)
		{attempted: true, succeeded: true},                                                       // 5: rollback
		{attempted: true, succeeded: true},                                                       // 6: rollback
		{attempted: false},                                                                       // 7: skip
	}

	sb := newTestAtomicSandbox(t, realWS)
	var rollbackOrder []string
	sb.writeResolvedHook = func(resolvedAbs string, data []byte, write func() error) error {
		rollbackOrder = append(rollbackOrder, filepath.Base(resolvedAbs))
		return write()
	}

	if err := sb.rollbackCommitOutcomes(entries, outcomes); err != nil {
		t.Fatalf("rollbackCommitOutcomes failed: %v", err)
	}

	wantOrder := []string{"item_06.txt", "item_05.txt", "item_04.txt", "item_02.txt", "item_00.txt"}
	if !slices.Equal(rollbackOrder, wantOrder) {
		t.Fatalf("rollback order = %v, want %v", rollbackOrder, wantOrder)
	}

	// Verify rolled-back entries were restored and skipped entries were untouched.
	for _, idx := range []int{0, 2, 4, 5, 6} {
		got, rerr := os.ReadFile(entries[idx].resolvedAbs)
		want := fmt.Sprintf("orig-%d\n", idx)
		if rerr != nil || string(got) != want {
			t.Fatalf("item_%02d.txt = %q err=%v, want %q", idx, string(got), rerr, want)
		}
	}
	for _, idx := range []int{1, 3, 7} {
		got, rerr := os.ReadFile(entries[idx].resolvedAbs)
		want := fmt.Sprintf("dirty-%d\n", idx)
		if rerr != nil || string(got) != want {
			t.Fatalf("skipped item_%02d.txt = %q err=%v, want %q", idx, string(got), rerr, want)
		}
	}
}

func TestCommitStagedDuplicateCanonicalPathFallsBackToSequential(t *testing.T) {
	wsDir := t.TempDir()
	realWS, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(realWS, "target.txt")
	alias := filepath.Join(realWS, "alias.txt")
	mustWriteFile(t, target, "initial\n")
	for i := range 5 {
		mustWriteFile(t, filepath.Join(realWS, fmt.Sprintf("other_%d.txt", i)), "orig\n")
	}

	sb := newTestAtomicSandbox(t, realWS)

	// Stage target.txt first, then 5 other files, then alias.txt (before alias becomes a symlink).
	// Then swap alias.txt to a symlink pointing to target.txt before commitStaged runs so both
	// stagedOrder entries resolve to the same canonical resolvedAbs (target.txt).
	absTarget, relTarget, err := sb.resolvePath("target.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := sb.stageWriteResolved(absTarget, relTarget, []byte("first-write\n"), nil, false); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		absO, relO, err := sb.resolvePath(fmt.Sprintf("other_%d.txt", i))
		if err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(absO, relO, []byte(fmt.Sprintf("other-new-%d\n", i)), nil, false); err != nil {
			t.Fatal(err)
		}
	}
	absAlias, relAlias, err := sb.resolvePath("alias.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := sb.stageWriteResolved(absAlias, relAlias, []byte("second-write-wins\n"), nil, false); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, alias); err != nil {
		t.Fatal(err)
	}

	if err := sb.commitStaged(); err != nil {
		t.Fatalf("commitStaged with duplicate canonical path failed: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "second-write-wins\n" {
		t.Fatalf("target.txt = %q err=%v, want %q", string(got), err, "second-write-wins\n")
	}
}

func TestCommitStagedParentChildConflictFallsBackSequentially(t *testing.T) {
	wsDir := t.TempDir()
	realWS, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	sb := newTestAtomicSandbox(t, realWS)
	for i := range 5 {
		rel := fmt.Sprintf("ok_%d.txt", i)
		abs, r, err := sb.resolvePath(rel)
		if err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(abs, r, []byte("ok\n"), nil, false); err != nil {
			t.Fatal(err)
		}
	}
	absFoo, relFoo, err := sb.resolvePath("conflict_node")
	if err != nil {
		t.Fatal(err)
	}
	if err := sb.stageWriteResolved(absFoo, relFoo, []byte("file\n"), nil, false); err != nil {
		t.Fatal(err)
	}
	absChild, relChild, err := sb.resolvePath("conflict_node/child.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := sb.stageWriteResolved(absChild, relChild, []byte("child\n"), nil, false); err != nil {
		t.Fatal(err)
	}
	if err := sb.commitStaged(); err == nil {
		t.Fatalf("expected parent/child staged commit to fail")
	}
	if _, err := os.Stat(filepath.Join(realWS, "conflict_node")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected rollback to leave no conflict_node file or empty dir, err=%v", err)
	}
}
