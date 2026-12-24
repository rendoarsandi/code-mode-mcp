package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"code-mode-mcp/internal/safepath"
)

func newTestAtomicSandbox(t *testing.T, realWS string) *sandbox {
	t.Helper()
	pinnedRoot, err := safepath.OpenRoot(realWS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pinnedRoot.Close() })
	return newExecSandbox(
		ExecRequest{Cwd: realWS},
		execConfig{maxOut: defaultMaxOutByte, timeoutMs: defaultExecTimeoutMs, atomic: true},
		realWS,
		realWS,
		pinnedRoot,
		context.Background(),
		newScratchConsole(defaultScratchMaxLines),
		nil,
	)
}

func TestPreBatchSnapshotReuseAndBoundedFallback(t *testing.T) {
	t.Run("in_memory_fast_path_reuses_originals_without_disk_reads", func(t *testing.T) {
		wsDir := t.TempDir()
		realWS, err := filepath.EvalSymlinks(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		fileA := filepath.Join(realWS, "a.txt")
		fileB := filepath.Join(realWS, "new.txt")
		fileFail := filepath.Join(realWS, "fail.txt")
		mustWriteFile(t, fileA, "orig-a\n")
		mustWriteFile(t, fileFail, "orig-fail\n")

		sb := newTestAtomicSandbox(t, realWS)
		var diskReads []string
		sb.preBatchDiskReadHook = func(resolvedAbs string) {
			diskReads = append(diskReads, resolvedAbs)
		}

		// Commit 1: single-batch happy path reuses s.originals with zero disk reads.
		absA, relA, err := sb.resolvePath("a.txt")
		if err != nil {
			t.Fatal(err)
		}
		absB, relB, err := sb.resolvePath("new.txt")
		if err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(absA, relA, []byte("v1-a\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(absB, relB, []byte("v1-new\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb.commitStaged(); err != nil {
			t.Fatalf("commitStaged failed: %v", err)
		}
		if len(diskReads) != 0 {
			t.Fatalf("expected 0 pre-batch disk reads on shell-free single-batch commit, got %v", diskReads)
		}
		gotA, err := os.ReadFile(fileA)
		if err != nil || string(gotA) != "v1-a\n" {
			t.Fatalf("unexpected a.txt: got=%q err=%v", string(gotA), err)
		}
		gotB, err := os.ReadFile(fileB)
		if err != nil || string(gotB) != "v1-new\n" {
			t.Fatalf("unexpected new.txt: got=%q err=%v", string(gotB), err)
		}

		// Fresh sandbox to verify rollback using s.originals fast path (existing + brand new file).
		mustWriteFile(t, fileA, "orig-a\n")
		_ = os.Remove(fileB)
		sb2 := newTestAtomicSandbox(t, realWS)
		diskReads = nil
		sb2.preBatchDiskReadHook = func(resolvedAbs string) {
			diskReads = append(diskReads, resolvedAbs)
		}
		sb2.writeResolvedHook = func(resolvedAbs string, data []byte, write func() error) error {
			if filepath.Clean(resolvedAbs) == filepath.Clean(fileFail) {
				return errors.New("simulated write failure on fail.txt")
			}
			return write()
		}
		absA2, relA2, _ := sb2.resolvePath("a.txt")
		absB2, relB2, _ := sb2.resolvePath("new.txt")
		absF2, relF2, _ := sb2.resolvePath("fail.txt")
		if err := sb2.stageWriteResolved(absA2, relA2, []byte("dirty-a\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb2.stageWriteResolved(absB2, relB2, []byte("dirty-new\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb2.stageWriteResolved(absF2, relF2, []byte("dirty-fail\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		res := finalizeExecResult(sb2, nil, "", nil, nil, execConfig{maxOut: defaultMaxOutByte, atomic: true}, time.Now())
		if res.Error == "" || !res.RolledBack {
			t.Fatalf("expected clean rollback, got %+v", res)
		}
		if len(diskReads) != 0 {
			t.Fatalf("expected 0 pre-batch disk reads during fast-path rollback, got %v", diskReads)
		}
		if got, err := os.ReadFile(fileA); err != nil || string(got) != "orig-a\n" {
			t.Fatalf("a.txt not restored to orig-a: got=%q err=%v", string(got), err)
		}
		if _, err := os.Stat(fileB); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("new.txt should be removed on rollback, stat err=%v", err)
		}
	})

	t.Run("multi_batch_commit_reuses_committed_data_without_disk_reads_and_rolls_back_batch2", func(t *testing.T) {
		wsDir := t.TempDir()
		realWS, err := filepath.EvalSymlinks(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		fileA := filepath.Join(realWS, "a.txt")
		fileB := filepath.Join(realWS, "b.txt")
		fileC := filepath.Join(realWS, "c.txt")
		fileFail := filepath.Join(realWS, "fail.txt")
		mustWriteFile(t, fileA, "v0\n")
		mustWriteFile(t, fileFail, "fail-orig\n")

		sb := newTestAtomicSandbox(t, realWS)
		var diskReads []string
		sb.preBatchDiskReadHook = func(resolvedAbs string) {
			diskReads = append(diskReads, resolvedAbs)
		}
		failOnBatch2 := false
		sb.writeResolvedHook = func(resolvedAbs string, data []byte, write func() error) error {
			if failOnBatch2 && filepath.Clean(resolvedAbs) == filepath.Clean(fileFail) {
				return errors.New("simulated batch 2 failure")
			}
			return write()
		}

		// Batch 1: modify a.txt, create b.txt, commit.
		absA, relA, _ := sb.resolvePath("a.txt")
		absB, relB, _ := sb.resolvePath("b.txt")
		if err := sb.stageWriteResolved(absA, relA, []byte("v1\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(absB, relB, []byte("b-v1\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb.commitStaged(); err != nil {
			t.Fatalf("Batch 1 commitStaged failed: %v", err)
		}
		if len(diskReads) != 0 {
			t.Fatalf("expected 0 disk reads in Batch 1, got %v", diskReads)
		}

		// Batch 2: re-edit a.txt, create c.txt, fail on fail.txt.
		failOnBatch2 = true
		absC, relC, _ := sb.resolvePath("c.txt")
		absFail, relFail, _ := sb.resolvePath("fail.txt")
		if err := sb.stageWriteResolved(absA, relA, []byte("v2\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(absC, relC, []byte("c-v2\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(absFail, relFail, []byte("fail-v2\n"), nil, false); err != nil {
			t.Fatal(err)
		}

		res := finalizeExecResult(sb, nil, "", nil, nil, execConfig{maxOut: defaultMaxOutByte, atomic: true}, time.Now())
		if res.Error == "" || !res.RolledBack {
			t.Fatalf("expected Batch 2 rollback, got %+v", res)
		}
		if len(diskReads) != 0 {
			t.Fatalf("expected 0 disk reads across both batches, got %v", diskReads)
		}
		if got, err := os.ReadFile(fileA); err != nil || string(got) != "v1\n" {
			t.Fatalf("a.txt should restore to Batch 1 content v1, got=%q err=%v", string(got), err)
		}
		if got, err := os.ReadFile(fileB); err != nil || string(got) != "b-v1\n" {
			t.Fatalf("b.txt should remain at Batch 1 content, got=%q err=%v", string(got), err)
		}
		if _, err := os.Stat(fileC); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("c.txt from failed Batch 2 should be removed, stat err=%v", err)
		}
		if !slices.Contains(res.EditedFiles, "a.txt") || !slices.Contains(res.EditedFiles, "b.txt") {
			t.Fatalf("expected Batch 1 files in EditedFiles, got %v", res.EditedFiles)
		}
		if slices.Contains(res.EditedFiles, "c.txt") || slices.Contains(res.EditedFiles, "fail.txt") {
			t.Fatalf("did not expect failed Batch 2 files in EditedFiles, got %v", res.EditedFiles)
		}
	})

	t.Run("post_shell_stale_cache_falls_back_to_bounded_disk_read_without_charging_quota", func(t *testing.T) {
		wsDir := t.TempDir()
		realWS, err := filepath.EvalSymlinks(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		fileA := filepath.Join(realWS, "a.txt")
		fileFail := filepath.Join(realWS, "fail.txt")
		mustWriteFile(t, fileA, "v0\n")
		mustWriteFile(t, fileFail, "fail-orig\n")

		sb := newTestAtomicSandbox(t, realWS)
		var diskReads []string
		sb.preBatchDiskReadHook = func(resolvedAbs string) {
			diskReads = append(diskReads, resolvedAbs)
		}

		// Batch 1 commits v1.
		absA, relA, _ := sb.resolvePath("a.txt")
		if err := sb.stageWriteResolved(absA, relA, []byte("v1\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb.commitStaged(); err != nil {
			t.Fatal(err)
		}

		// Simulate a shell command modifying a.txt on disk and invalidating committedData.
		sb.shellExecuted = true
		sb.invalidateCommittedData()
		mustWriteFile(t, fileA, "shell-v1\n")

		// Stage Batch 2 and force a failure on fail.txt to verify rollback uses disk snapshot.
		sb.writeResolvedHook = func(resolvedAbs string, data []byte, write func() error) error {
			if filepath.Clean(resolvedAbs) == filepath.Clean(fileFail) {
				return errors.New("simulated failure after shell")
			}
			return write()
		}
		absFail, relFail, _ := sb.resolvePath("fail.txt")
		if err := sb.stageWriteResolved(absA, relA, []byte("v2\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(absFail, relFail, []byte("fail-v2\n"), nil, false); err != nil {
			t.Fatal(err)
		}

		quotaBefore := sb.ledger.remainingReadBytes()
		err = sb.commitStaged()
		quotaAfter := sb.ledger.remainingReadBytes()
		if err == nil {
			t.Fatalf("expected commitStaged to fail")
		}
		if quotaAfter != quotaBefore {
			t.Fatalf("pre-batch disk snapshot must not charge read quota: before=%d after=%d", quotaBefore, quotaAfter)
		}
		if !slices.Contains(diskReads, absA) {
			t.Fatalf("expected disk read fallback for %s after shell execution, got %v", absA, diskReads)
		}
		if got, rerr := os.ReadFile(fileA); rerr != nil || string(got) != "shell-v1\n" {
			t.Fatalf("a.txt should restore to post-shell disk content shell-v1, got=%q err=%v", string(got), rerr)
		}
	})

	t.Run("disabled_cache_missing_committed_data_and_running_jobs_fall_back_to_disk", func(t *testing.T) {
		wsDir := t.TempDir()
		realWS, err := filepath.EvalSymlinks(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		fileA := filepath.Join(realWS, "a.txt")
		mustWriteFile(t, fileA, "orig\n")

		// 1. committedDataDisabled = true
		sb1 := newTestAtomicSandbox(t, realWS)
		var reads1 []string
		sb1.preBatchDiskReadHook = func(resolvedAbs string) { reads1 = append(reads1, resolvedAbs) }
		sb1.disableCommittedData()
		absA, relA, _ := sb1.resolvePath("a.txt")
		if err := sb1.stageWriteResolved(absA, relA, []byte("next1\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb1.commitStaged(); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(reads1, absA) {
			t.Fatalf("expected disk fallback when committedDataDisabled=true, got %v", reads1)
		}

		// 2. committedOnDisk[abs] = true without committedData (and shellExecuted = false)
		sb2 := newTestAtomicSandbox(t, realWS)
		var reads2 []string
		sb2.preBatchDiskReadHook = func(resolvedAbs string) { reads2 = append(reads2, resolvedAbs) }
		absA2, relA2, _ := sb2.resolvePath("a.txt")
		sb2.committedOnDisk[absA2] = true
		sb2.committedData = nil
		if err := sb2.stageWriteResolved(absA2, relA2, []byte("next2\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb2.commitStaged(); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(reads2, absA2) {
			t.Fatalf("expected disk fallback when committedOnDisk=true without committedData, got %v", reads2)
		}

		// 3. globalJobs.HasRunningJobs() == true
		detached, job, _, _, _, _, jerr := globalJobs.RunWithDetach(context.Background(), "test-prebatch-job", realWS, "sleep 10", "", 20)
		if jerr != nil || !detached || job == nil {
			t.Fatalf("failed to start background job: detached=%v job=%v err=%v", detached, job, jerr)
		}
		t.Cleanup(func() {
			_, _ = globalJobs.Kill("test-prebatch-job", realWS, job.id)
			globalJobs.Remove(job.id)
		})
		if !globalJobs.HasRunningJobs() {
			t.Fatalf("expected globalJobs.HasRunningJobs() == true")
		}
		sb3 := newTestAtomicSandbox(t, realWS)
		var reads3 []string
		sb3.preBatchDiskReadHook = func(resolvedAbs string) { reads3 = append(reads3, resolvedAbs) }
		absA3, relA3, _ := sb3.resolvePath("a.txt")
		if err := sb3.stageWriteResolved(absA3, relA3, []byte("next3\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb3.commitStaged(); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(reads3, absA3) {
			t.Fatalf("expected disk fallback when globalJobs.HasRunningJobs()=true, got %v", reads3)
		}
	})

	t.Run("symlink_retargeted_path_falls_back_to_disk_read", func(t *testing.T) {
		wsDir := t.TempDir()
		realWS, err := filepath.EvalSymlinks(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		fileA := filepath.Join(realWS, "a.txt")
		target := filepath.Join(realWS, "target.txt")
		fileFail := filepath.Join(realWS, "fail.txt")
		mustWriteFile(t, fileA, "orig-a\n")
		mustWriteFile(t, target, "target-orig\n")
		mustWriteFile(t, fileFail, "fail-orig\n")

		sb := newTestAtomicSandbox(t, realWS)
		var diskReads []string
		sb.preBatchDiskReadHook = func(resolvedAbs string) {
			diskReads = append(diskReads, resolvedAbs)
		}
		sb.writeResolvedHook = func(resolvedAbs string, data []byte, write func() error) error {
			if filepath.Clean(resolvedAbs) == filepath.Clean(fileFail) {
				return errors.New("simulated failure after symlink retarget")
			}
			return write()
		}

		absA, relA, _ := sb.resolvePath("a.txt")
		absFail, relFail, _ := sb.resolvePath("fail.txt")
		if err := sb.stageWriteResolved(absA, relA, []byte("new-a\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb.stageWriteResolved(absFail, relFail, []byte("new-fail\n"), nil, false); err != nil {
			t.Fatal(err)
		}

		// Retarget a.txt to an in-workspace symlink pointing to target.txt before commit.
		if err := os.Remove(fileA); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, fileA); err != nil {
			t.Fatal(err)
		}

		if err := sb.commitStaged(); err == nil {
			t.Fatalf("expected commitStaged to fail on fail.txt")
		}
		if !slices.Contains(diskReads, target) {
			t.Fatalf("expected disk read fallback for retargeted path %s, got %v", target, diskReads)
		}
		gotTarget, err := os.ReadFile(target)
		if err != nil || string(gotTarget) != "target-orig\n" {
			t.Fatalf("retargeted file should restore to target-orig, got=%q err=%v", string(gotTarget), err)
		}
	})

	t.Run("oversized_pre_batch_file_preserves_fallback_order_and_truthful_rollback_failure", func(t *testing.T) {
		wsDir := t.TempDir()
		realWS, err := filepath.EvalSymlinks(wsDir)
		if err != nil {
			t.Fatal(err)
		}
		bigFile := filepath.Join(realWS, "big.txt")
		smallFile := filepath.Join(realWS, "small.txt")
		fileFail := filepath.Join(realWS, "fail.txt")
		mustWriteFile(t, bigFile, strings.Repeat("X", 64))
		mustWriteFile(t, smallFile, "0123456789")
		mustWriteFile(t, fileFail, "fail-orig\n")

		sb := newTestAtomicSandbox(t, realWS)
		sb.preBatchSnapshotMaxBytes = 16

		// 1. Oversized disk file falls back to prevCommitted first.
		existed, readable, data := sb.readPreBatchSnapshot(bigFile, bigFile, []byte("prev-commit"), true)
		if !existed || !readable || string(data) != "prev-commit" {
			t.Fatalf("expected prevCommitted fallback, got existed=%v readable=%v data=%q", existed, readable, string(data))
		}

		// 2. Without prevCommitted, falls back to s.originals[origAbs] when orig.existed is true.
		sb.originals[bigFile] = origFileSnap{existed: true, data: []byte("orig-snap")}
		existed, readable, data = sb.readPreBatchSnapshot(bigFile, bigFile, nil, false)
		if !existed || !readable || string(data) != "orig-snap" {
			t.Fatalf("expected originals fallback, got existed=%v readable=%v data=%q", existed, readable, string(data))
		}

		// 3. Exhausting read quota must not prevent bounded disk snapshot reads.
		if err := sb.ledger.recordReadBytes(maxReadBytesPerExec); err != nil {
			t.Fatal(err)
		}
		existed, readable, data = sb.readPreBatchSnapshot(smallFile, smallFile, nil, false)
		if !existed || !readable || string(data) != "0123456789" {
			t.Fatalf("expected uncharged bounded read to succeed despite exhausted quota, got existed=%v readable=%v data=%q", existed, readable, string(data))
		}

		// 4. Without prevCommitted or existing original, oversized file marks readable=false
		//    and rollbackCommitBatch reports rollback failure truthfully.
		newBig := filepath.Join(realWS, "newbig.txt")
		sb2 := newTestAtomicSandbox(t, realWS)
		sb2.preBatchSnapshotMaxBytes = 16
		sb2.shellExecuted = true
		sb2.writeResolvedHook = func(resolvedAbs string, data []byte, write func() error) error {
			if filepath.Clean(resolvedAbs) == filepath.Clean(fileFail) {
				return errors.New("simulated failure after oversized write")
			}
			return write()
		}

		absNewBig, relNewBig, _ := sb2.resolvePath("newbig.txt")
		absFail, relFail, _ := sb2.resolvePath("fail.txt")
		// Stage while newbig.txt does not exist (originals[newbig.txt].existed == false).
		if err := sb2.stageWriteResolved(absNewBig, relNewBig, []byte("small-new\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := sb2.stageWriteResolved(absFail, relFail, []byte("fail-new\n"), nil, false); err != nil {
			t.Fatal(err)
		}
		// Materialize an oversized file at newbig.txt before commit.
		mustWriteFile(t, newBig, strings.Repeat("Z", 64))

		res := finalizeExecResult(sb2, nil, "", nil, nil, execConfig{maxOut: defaultMaxOutByte, atomic: true}, time.Now())
		if res.RolledBack {
			t.Fatalf("expected RolledBack=false when oversized pre-batch snapshot cannot be restored, got %+v", res)
		}
		if !strings.Contains(res.Error, "rollback failed") || !strings.Contains(res.Error, "pre-batch content unavailable") {
			t.Fatalf("expected truthful rollback failure error, got %q", res.Error)
		}
	})
}
