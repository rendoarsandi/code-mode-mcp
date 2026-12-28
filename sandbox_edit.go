package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"

	"code-mode-mcp/internal/safepath"
)

const maxPreBatchSnapshotBytes int64 = maxReadBytesPerExec

type origFileSnap struct {
	existed bool
	data    []byte
}

func (s *sandbox) recordOriginal(abs, rel string) error {
	if _, exists := s.originals[abs]; exists {
		return nil
	}
	data, err := s.readDiskFileBounded(abs)
	if err == nil {
		s.originals[abs] = origFileSnap{existed: true, data: data}
	} else if errors.Is(err, os.ErrNotExist) {
		s.originals[abs] = origFileSnap{existed: false}
	} else {
		return err
	}
	s.originalOrder = append(s.originalOrder, rel)
	s.absByRel[rel] = abs
	return nil
}

func (s *sandbox) checkWriteAllowed(abs, rel string) error {
	return s.checkWriteAllowedData(abs, rel, nil)
}

func (s *sandbox) checkWriteAllowedData(abs, rel string, pendingData []byte) error {
	if s.readOnly {
		return errors.New("write operations are disabled in read-only mode (code_read)")
	}
	if !s.allowShell {
		relGit := isGitMetadataPath(rel)
		absGit := !relGit && isGitMetadataPath(abs)
		if relGit || absGit || s.isBareGitMetadataWriteWithData(abs, pendingData) {
			display := rel
			if display == "" || (!relGit && absGit && abs != "") {
				display = abs
			}
			return fmt.Errorf("writing to %q is blocked when shell execution is disabled (allowShell=false)", display)
		}
	}
	return nil
}

func (s *sandbox) invalidateDirCachePath(path string) {
	s.dirCache.Invalidate(path)
}

func (s *sandbox) invalidateCommittedData() {
	s.committedData = nil
	s.commonDirEntriesDiskCache = nil
	s.gitValidationCache = nil
	s.invalidateGlobalGitValidationCache()
	s.invalidateGlobalZipMetaCache()
	s.closeZipCache()
	s.dirCache.Clear()
}

func (s *sandbox) disableCommittedData() {
	s.committedDataDisabled = true
	s.committedData = nil
	s.commonDirEntriesDiskCache = nil
	s.gitValidationCacheDisabled = true
	s.gitValidationCache = nil
	s.invalidateGlobalGitValidationCache()
	s.invalidateGlobalZipMetaCache()
	s.closeZipCache()
	s.dirCache.Disable()
}

func (s *sandbox) invalidateGitValidationForWrittenPath(resolvedAbs string, data []byte, lstatChecked, isSymlink bool) {
	if s.gitValidationCache == nil && globalGitValidation.isEmpty() {
		return
	}
	cp := filepath.Clean(resolvedAbs)
	if !lstatChecked {
		info, err := os.Lstat(cp)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			isSymlink = true
		}
	}
	if isSymlink || isGitMetadataPath(cp) || s.isBareGitMetadataWriteWithData(cp, data) {
		s.gitValidationCache = nil
		if isSymlink {
			s.invalidateGlobalGitValidationCache(filepath.Dir(cp), cp)
		} else {
			s.invalidateGlobalGitValidationCacheCanonical(filepath.Dir(cp))
		}
		return
	}
	if s.gitValidationCache != nil {
		for k, entry := range s.gitValidationCache {
			if entry.fingerprint == nil || entry.fingerprint.overflow || entry.fingerprint.tracksPath(cp) {
				delete(s.gitValidationCache, k)
			}
		}
		if len(s.gitValidationCache) == 0 {
			s.gitValidationCache = nil
		}
	}
	if globalGitValidation.invalidatePath(cp) {
		s.gitValidationCache = nil
	}
}

func (s *sandbox) afterWriteResolvedFileWithHint(resolvedAbs string, data []byte, knownRegular bool) {
	lstatChecked, isSymlink := s.invalidateCommonDirCacheForPathWithHint(resolvedAbs, knownRegular)
	s.invalidateZipCachePath(resolvedAbs)
	s.invalidateGitValidationForWrittenPath(resolvedAbs, data, lstatChecked, isSymlink)
}

func (s *sandbox) canonicalRoot() (string, error) {
	if s.realRoot != "" {
		return s.realRoot, nil
	}
	realRoot, err := filepath.EvalSymlinks(s.root)
	if err != nil {
		return "", fmt.Errorf("failed to resolve workspace root %q: %w", s.root, err)
	}
	return realRoot, nil
}

func (s *sandbox) writeResolvedFile(resolvedAbs string, data []byte) error {
	doWrite := func() error {
		var (
			createdParents bool
			err            error
		)
		if s.pinnedRoot != nil {
			createdParents, err = s.pinnedRoot.WriteRegularFile(resolvedAbs, data, 0644)
		} else {
			realRoot, rerr := s.canonicalRoot()
			if rerr != nil {
				return rerr
			}
			createdParents, err = safepath.WriteRegularFileContained(realRoot, resolvedAbs, data, 0644)
		}
		if createdParents {
			s.invalidateDirCachePath(filepath.Dir(resolvedAbs))
		}
		if err != nil {
			return err
		}
		s.afterWriteResolvedFileWithHint(resolvedAbs, data, true)
		return nil
	}
	if s.writeResolvedHook != nil {
		return s.writeResolvedHook(resolvedAbs, data, doWrite)
	}
	return doWrite()
}

func (s *sandbox) removeResolvedFile(resolvedAbs string) error {
	if s.pinnedRoot != nil {
		return s.pinnedRoot.RemoveFile(resolvedAbs)
	}
	realRoot, err := s.canonicalRoot()
	if err != nil {
		return err
	}
	return safepath.RemoveFileContained(realRoot, resolvedAbs)
}

// stageWriteResolved stages or writes a file whose path was already resolved and
// checked for write permission in the current synchronous host call.
// When hasOrig is true, origData is stored directly as the original snapshot if
// abs has not been recorded yet, avoiding a redundant disk read and copy.
// Callers must pass a fresh, unmutated data slice.
func (s *sandbox) stageWriteResolved(abs, rel string, data []byte, origData []byte, hasOrig bool) error {
	writeLen := int64(len(data))
	if writeLen > s.ledger.remainingWriteBytes() {
		return writeQuotaExceededError()
	}
	if err := s.ledger.recordWriteBytes(writeLen); err != nil {
		return err
	}
	if _, exists := s.originals[abs]; !exists {
		if hasOrig {
			s.originals[abs] = origFileSnap{existed: true, data: origData}
			s.originalOrder = append(s.originalOrder, rel)
			s.absByRel[rel] = abs
		} else if err := s.recordOriginal(abs, rel); err != nil {
			return err
		}
	}
	delete(s.netDiffCache, abs)
	if s.dryRun || s.atomic {
		_, exists := s.staged[abs]
		if !exists {
			s.stagedOrder = append(s.stagedOrder, abs)
		}
		s.staged[abs] = data
		s.indexStagedPath(abs, data, !exists)
		return nil
	}
	if err := s.checkWriteAllowedData(abs, rel, data); err != nil {
		return err
	}
	if err := s.writeResolvedFile(abs, data); err != nil {
		return err
	}
	s.committedOnDisk[abs] = true
	s.indexCommittedPathWithHint(abs, true)
	if !s.committedDataDisabled {
		if s.committedData == nil {
			s.committedData = make(map[string][]byte)
		}
		s.committedData[abs] = data
	}
	return nil
}

type commitBatchError struct {
	commitErr   error
	rollbackErr error
}

func (e *commitBatchError) Error() string {
	if e.rollbackErr != nil {
		return fmt.Sprintf("%v (rollback failed: %v)", e.commitErr, e.rollbackErr)
	}
	return e.commitErr.Error()
}

func (e *commitBatchError) Unwrap() []error {
	if e.rollbackErr != nil {
		return []error{e.commitErr, e.rollbackErr}
	}
	return []error{e.commitErr}
}

func isCommitRollbackFailed(err error) bool {
	var cbe *commitBatchError
	return errors.As(err, &cbe) && cbe.rollbackErr != nil
}

type preBatchFileState struct {
	existed        bool
	readable       bool
	data           []byte
	wasCommitted   bool
	hasCommitted   bool
	committedBytes []byte
}

type stagedCommitEntry struct {
	origAbs     string
	resolvedAbs string
	resolvedRel string
	data        []byte
	pre         preBatchFileState
}

func (s *sandbox) maxPreBatchSnapshotLimit() int64 {
	if s.preBatchSnapshotMaxBytes > 0 {
		return s.preBatchSnapshotMaxBytes
	}
	return maxPreBatchSnapshotBytes
}

func (s *sandbox) readPreBatchSnapshot(origAbs, resolvedAbs string, prevCommitted []byte, hasPrevCommitted bool) (existed bool, readable bool, data []byte) {
	if s.preBatchDiskReadHook != nil {
		s.preBatchDiskReadHook(resolvedAbs)
	}
	var rf safepath.RegularFile
	if err := s.openRegularFileRawInto(resolvedAbs, &rf); err == nil {
		defer rf.Close()
		buf, rerr := s.readRawFileUnchargedBounded(&rf, s.maxPreBatchSnapshotLimit())
		if rerr == nil {
			return true, true, buf
		}
	} else if errors.Is(err, os.ErrNotExist) {
		return false, true, nil
	}
	if hasPrevCommitted {
		return true, true, prevCommitted
	}
	if orig, ok := s.originals[origAbs]; ok && orig.existed {
		return true, true, orig.data
	}
	return true, false, nil
}

func (s *sandbox) restorePreBatchTracking(origAbs string, pre preBatchFileState) {
	if pre.wasCommitted {
		if s.committedOnDisk == nil {
			s.committedOnDisk = make(map[string]bool)
		}
		s.committedOnDisk[origAbs] = true
		if !s.committedDataDisabled {
			if pre.hasCommitted {
				if s.committedData == nil {
					s.committedData = make(map[string][]byte)
				}
				s.committedData[origAbs] = pre.committedBytes
			} else {
				delete(s.committedData, origAbs)
			}
		}
	} else {
		delete(s.committedOnDisk, origAbs)
		delete(s.committedData, origAbs)
	}
}

type stagedWriteOutcome struct {
	attempted      bool
	succeeded      bool
	createdParents bool
	err            error
}

func (s *sandbox) recordCommittedEntry(entry stagedCommitEntry) {
	s.committedOnDisk[entry.origAbs] = true
	s.indexCommittedPathWithHint(entry.origAbs, filepath.Clean(entry.origAbs) == filepath.Clean(entry.resolvedAbs))
	if entry.resolvedAbs != entry.origAbs {
		s.indexCommittedPathWithHint(entry.resolvedAbs, true)
	}
	if !s.committedDataDisabled {
		s.committedData[entry.origAbs] = entry.data
	}
}

func (s *sandbox) rollbackCommitEntry(e stagedCommitEntry, markUnknownOnFail bool) error {
	delete(s.netDiffCache, e.origAbs)
	markFailed := func() {
		if !markUnknownOnFail {
			return
		}
		if s.committedOnDisk == nil {
			s.committedOnDisk = make(map[string]bool)
		}
		s.committedOnDisk[e.origAbs] = true
		delete(s.committedData, e.origAbs)
		s.invalidateDirCachePath(e.resolvedAbs)
		s.invalidateCommonDirCacheForPath(e.resolvedAbs)
		s.invalidateZipCachePath(e.resolvedAbs)
		s.invalidateGitValidationForWrittenPath(e.resolvedAbs, nil, false, false)
	}
	if e.pre.existed {
		if !e.pre.readable {
			markFailed()
			return fmt.Errorf("rollback %s: pre-batch content unavailable", e.resolvedRel)
		}
		if rerr := s.writeResolvedFile(e.resolvedAbs, e.pre.data); rerr != nil {
			markFailed()
			return fmt.Errorf("rollback %s: %w", e.resolvedRel, rerr)
		}
		s.restorePreBatchTracking(e.origAbs, e.pre)
		return nil
	}
	if rerr := s.removeResolvedFile(e.resolvedAbs); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		markFailed()
		return fmt.Errorf("rollback %s: %w", e.resolvedRel, rerr)
	}
	s.invalidateDirCachePath(e.resolvedAbs)
	s.invalidateCommonDirCacheForPath(e.resolvedAbs)
	s.invalidateZipCachePath(e.resolvedAbs)
	s.invalidateGitValidationForWrittenPath(e.resolvedAbs, nil, false, false)
	s.restorePreBatchTracking(e.origAbs, e.pre)
	return nil
}

func (s *sandbox) rollbackCommitBatch(entries []stagedCommitEntry, failedIdx int, writeErr error) error {
	s.dirCache.Clear()
	var rbErrs []error

	// If the failing entry was truncated in place before failing, restore or
	// remove it so no partial write remains on disk.
	if safepath.IsWriteAfterTruncate(writeErr) {
		if rerr := s.rollbackCommitEntry(entries[failedIdx], true); rerr != nil {
			rbErrs = append(rbErrs, rerr)
		}
	}

	// Revert all earlier files written in this batch in reverse order.
	for i := failedIdx - 1; i >= 0; i-- {
		if rerr := s.rollbackCommitEntry(entries[i], false); rerr != nil {
			rbErrs = append(rbErrs, rerr)
		}
	}

	return errors.Join(rbErrs...)
}

func (s *sandbox) rollbackCommitOutcomes(entries []stagedCommitEntry, outcomes []stagedWriteOutcome) error {
	s.dirCache.Clear()
	var rbErrs []error

	// Revert every entry that succeeded or was truncated before failing in
	// deterministic reverse index order.
	for i := len(entries) - 1; i >= 0; i-- {
		o := outcomes[i]
		if o.succeeded {
			if rerr := s.rollbackCommitEntry(entries[i], false); rerr != nil {
				rbErrs = append(rbErrs, rerr)
			}
		} else if safepath.IsWriteAfterTruncate(o.err) {
			if rerr := s.rollbackCommitEntry(entries[i], true); rerr != nil {
				rbErrs = append(rbErrs, rerr)
			}
		}
	}

	return errors.Join(rbErrs...)
}

func (s *sandbox) commitStaged() error {
	if s.dryRun || len(s.stagedOrder) == 0 {
		return nil
	}
	// Clear cached parent directories before re-verifying staged paths so any
	// external directory-to-symlink swap between stage and commit is caught.
	s.dirCache.Clear()

	n := len(s.stagedOrder)
	noHooks := s.writeResolvedHook == nil && s.preBatchDiskReadHook == nil
	type resolvedStagedPath struct {
		abs string
		rel string
		err error
	}
	resolved := make([]resolvedStagedPath, n)
	if n > 4 && noHooks && s.resolveHook == nil {
		runParallelWaves(nil, n, 0, func(_, idx int) int {
			rAbs, rRel, err := s.resolvePath(s.stagedOrder[idx])
			resolved[idx] = resolvedStagedPath{abs: rAbs, rel: rRel, err: err}
			return 0
		})
	} else {
		for idx, abs := range s.stagedOrder {
			rAbs, rRel, err := s.resolvePath(abs)
			resolved[idx] = resolvedStagedPath{abs: rAbs, rel: rRel, err: err}
		}
	}

	entries := make([]stagedCommitEntry, 0, n)
	hasDuplicateResolved := false
	var seenResolved map[string]struct{}
	if n > 4 && noHooks {
		seenResolved = make(map[string]struct{}, n)
	}
	hasRunningJobs := globalJobs.HasRunningJobs()

	// Pre-flight validate all staged paths sequentially on the coordinator
	// goroutine before writing anything to disk so atomic commits cannot
	// partially materialize a bare Git repository.
	for i, abs := range s.stagedOrder {
		r := resolved[i]
		if r.err != nil {
			return &commitBatchError{commitErr: r.err}
		}
		resolvedAbs, resolvedRel := r.abs, r.rel
		data := s.staged[abs]
		if resolvedAbs != abs {
			s.indexStagedPath(resolvedAbs, data, true)
		}
		if err := s.checkWriteAllowedData(resolvedAbs, resolvedRel, data); err != nil {
			return &commitBatchError{commitErr: err}
		}
		if seenResolved != nil {
			cleanResolved := filepath.Clean(resolvedAbs)
			if _, dup := seenResolved[cleanResolved]; dup {
				hasDuplicateResolved = true
			} else {
				seenResolved[cleanResolved] = struct{}{}
			}
		}
		var (
			prevCommitted    []byte
			hasPrevCommitted bool
		)
		if !s.committedDataDisabled && s.committedData != nil {
			prevCommitted, hasPrevCommitted = s.committedData[abs]
		}
		wasCommitted := s.committedOnDisk[abs]
		var (
			existed  bool
			readable bool
			preData  []byte
		)
		samePath := resolvedAbs == abs || filepath.Clean(resolvedAbs) == filepath.Clean(abs)
		inMemoryFresh := samePath && !s.committedDataDisabled && !hasRunningJobs
		if inMemoryFresh && hasPrevCommitted {
			existed, readable, preData = true, true, prevCommitted
		} else if inMemoryFresh && !wasCommitted && !s.shellExecuted {
			if orig, ok := s.originals[abs]; ok {
				existed, readable, preData = orig.existed, true, orig.data
			} else {
				existed, readable, preData = s.readPreBatchSnapshot(abs, resolvedAbs, prevCommitted, hasPrevCommitted)
			}
		} else {
			existed, readable, preData = s.readPreBatchSnapshot(abs, resolvedAbs, prevCommitted, hasPrevCommitted)
		}
		entries = append(entries, stagedCommitEntry{
			origAbs:     abs,
			resolvedAbs: resolvedAbs,
			resolvedRel: resolvedRel,
			data:        data,
			pre: preBatchFileState{
				existed:        existed,
				readable:       readable,
				data:           preData,
				wasCommitted:   wasCommitted,
				hasCommitted:   hasPrevCommitted,
				committedBytes: prevCommitted,
			},
		})
	}
	if !s.committedDataDisabled && s.committedData == nil {
		s.committedData = make(map[string][]byte, len(entries))
	}

	if !hasDuplicateResolved && seenResolved != nil {
		for p := range seenResolved {
			for d := filepath.Dir(p); d != p; d = filepath.Dir(d) {
				if _, conflict := seenResolved[d]; conflict {
					hasDuplicateResolved = true
					break
				}
				p = d
			}
			if hasDuplicateResolved {
				break
			}
		}
	}

	if len(entries) > 4 && !hasDuplicateResolved && noHooks {
		var realRoot string
		if s.pinnedRoot == nil {
			var rerr error
			realRoot, rerr = s.canonicalRoot()
			if rerr != nil {
				return &commitBatchError{commitErr: rerr}
			}
		}

		outcomes := make([]stagedWriteOutcome, len(entries))
		var aborted atomic.Bool
		var next atomic.Int64
		workers := min(max(runtime.NumCPU(), 2), maxWaveWorkers, len(entries))
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for {
					if aborted.Load() {
						return
					}
					idx := int(next.Add(1) - 1)
					if idx >= len(entries) || aborted.Load() {
						return
					}
					entry := entries[idx]
					var (
						createdParents bool
						err            error
					)
					if s.pinnedRoot != nil {
						createdParents, err = s.pinnedRoot.WriteRegularFile(entry.resolvedAbs, entry.data, 0644)
					} else {
						createdParents, err = safepath.WriteRegularFileContained(realRoot, entry.resolvedAbs, entry.data, 0644)
					}
					outcomes[idx] = stagedWriteOutcome{
						attempted:      true,
						succeeded:      err == nil,
						createdParents: createdParents,
						err:            err,
					}
					if err != nil {
						aborted.Store(true)
						return
					}
				}
			}()
		}
		wg.Wait()

		firstErrIdx := -1
		for i, o := range outcomes {
			if o.createdParents {
				s.invalidateDirCachePath(filepath.Dir(entries[i].resolvedAbs))
			}
			if o.err != nil && firstErrIdx < 0 {
				firstErrIdx = i
			}
		}
		if firstErrIdx >= 0 {
			for i, o := range outcomes {
				if o.succeeded {
					s.afterWriteResolvedFileWithHint(entries[i].resolvedAbs, entries[i].data, true)
					s.recordCommittedEntry(entries[i])
				}
			}
			rbErr := s.rollbackCommitOutcomes(entries, outcomes)
			if rbErr != nil {
				s.rollbackFailed = true
			}
			return &commitBatchError{
				commitErr:   outcomes[firstErrIdx].err,
				rollbackErr: rbErr,
			}
		}
		for _, entry := range entries {
			s.afterWriteResolvedFileWithHint(entry.resolvedAbs, entry.data, true)
			s.recordCommittedEntry(entry)
		}
	} else {
		for k, entry := range entries {
			if err := s.writeResolvedFile(entry.resolvedAbs, entry.data); err != nil {
				rbErr := s.rollbackCommitBatch(entries, k, err)
				if rbErr != nil {
					s.rollbackFailed = true
				}
				return &commitBatchError{
					commitErr:   err,
					rollbackErr: rbErr,
				}
			}
			s.recordCommittedEntry(entry)
		}
	}

	s.staged = make(map[string][]byte)
	s.stagedOrder = nil
	s.stagedCommonDirs = nil
	return nil
}

func (s *sandbox) revertAll() (int, error) {
	reverted := len(s.originalOrder)
	var firstErr error
	if !s.dryRun {
		// Clear cached parent directories before re-verifying reverted paths so
		// any directory-to-symlink swap prior to revert is caught.
		s.dirCache.Clear()
		for _, rel := range s.originalOrder {
			abs := s.absByRel[rel]
			if !s.committedOnDisk[abs] {
				continue
			}
			orig := s.originals[abs]
			if orig.existed {
				if err := s.checkWriteAllowedData(abs, rel, orig.data); err != nil {
					if firstErr == nil {
						firstErr = err
					}
					continue
				}
				if err := s.writeResolvedFile(abs, orig.data); err != nil && firstErr == nil {
					firstErr = err
				}
			} else {
				if cerr := s.checkWriteAllowed(abs, rel); cerr != nil {
					if firstErr == nil {
						firstErr = cerr
					}
					continue
				}
				if err := s.removeResolvedFile(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
					if firstErr == nil {
						firstErr = err
					}
				} else {
					s.invalidateDirCachePath(abs)
					s.invalidateCommonDirCacheForPath(abs)
					s.invalidateZipCachePath(abs)
				}
			}
		}
	}
	s.staged = make(map[string][]byte)
	s.stagedOrder = nil
	s.stagedOrCommittedLayout = nil
	s.stagedCommonDirs = nil
	s.committedCommonDirs = nil
	s.commonDirDiskCache = nil
	s.commonDirEntriesDiskCache = nil
	s.workspaceCommonDirs = nil
	s.invalidateGlobalWorkspaceCommonDirCache()
	s.originals = make(map[string]origFileSnap)
	s.originalOrder = nil
	s.absByRel = make(map[string]string)
	s.committedOnDisk = make(map[string]bool)
	s.invalidateCommittedData()
	s.netDiffCache = make(map[string]cachedNetDiff)
	s.diffBytes = 0
	if firstErr == nil {
		s.rollbackFailed = false
	}
	return reverted, firstErr
}
