package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"code-mode-mcp/internal/safepath"
)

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
	s.gitDirHeadDiskCache = nil
	s.lastGitDirProbePath = ""
	s.lastGitDirProbe = gitDirProbeLookup{}
	s.gitValidationCache = nil
	s.invalidateGlobalGitValidationCache()
	s.invalidateGlobalGitDirProbeCache()
	s.closeZipCache()
	s.dirCache.Clear()
}

func (s *sandbox) disableCommittedData() {
	s.committedDataDisabled = true
	s.committedData = nil
	s.commonDirEntriesDiskCache = nil
	s.gitDirHeadDiskCache = nil
	s.lastGitDirProbePath = ""
	s.lastGitDirProbe = gitDirProbeLookup{}
	s.gitValidationCacheDisabled = true
	s.gitValidationCache = nil
	s.invalidateGlobalGitValidationCache()
	s.invalidateGlobalGitDirProbeCache()
	s.closeZipCache()
	s.dirCache.Disable()
}

func (s *sandbox) writeContainedFile(abs string, data []byte) error {
	resolvedAbs, resolvedRel, err := s.resolvePath(abs)
	if err != nil {
		return err
	}
	if err := s.checkWriteAllowedData(resolvedAbs, resolvedRel, data); err != nil {
		return err
	}
	return s.writeResolvedFile(resolvedAbs, data)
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

func (s *sandbox) commitStaged() error {
	if s.dryRun || len(s.stagedOrder) == 0 {
		return nil
	}
	// Clear cached parent directories before re-verifying staged paths so any
	// external directory-to-symlink swap between stage and commit is caught.
	s.dirCache.Clear()
	type stagedCommit struct {
		origAbs     string
		resolvedAbs string
		data        []byte
	}
	entries := make([]stagedCommit, 0, len(s.stagedOrder))
	// Pre-flight validate all staged paths before writing anything to disk
	// so atomic commits cannot partially materialize a bare Git repository.
	for _, abs := range s.stagedOrder {
		resolvedAbs, resolvedRel, err := s.resolvePath(abs)
		if err != nil {
			return err
		}
		data := s.staged[abs]
		if resolvedAbs != abs {
			s.indexStagedPath(resolvedAbs, data, true)
		}
		if err := s.checkWriteAllowedData(resolvedAbs, resolvedRel, data); err != nil {
			return err
		}
		entries = append(entries, stagedCommit{
			origAbs:     abs,
			resolvedAbs: resolvedAbs,
			data:        data,
		})
	}
	if !s.committedDataDisabled && s.committedData == nil {
		s.committedData = make(map[string][]byte, len(entries))
	}
	for _, entry := range entries {
		if err := s.writeResolvedFile(entry.resolvedAbs, entry.data); err != nil {
			return err
		}
		s.committedOnDisk[entry.origAbs] = true
		s.indexCommittedPathWithHint(entry.origAbs, filepath.Clean(entry.origAbs) == filepath.Clean(entry.resolvedAbs))
		if entry.resolvedAbs != entry.origAbs {
			s.indexCommittedPathWithHint(entry.resolvedAbs, true)
		}
		if !s.committedDataDisabled {
			s.committedData[entry.origAbs] = entry.data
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
				if err := s.writeContainedFile(abs, orig.data); err != nil && firstErr == nil {
					firstErr = err
				}
			} else {
				resolvedAbs, resolvedRel, rerr := s.resolvePath(abs)
				if rerr != nil {
					if firstErr == nil {
						firstErr = rerr
					}
					continue
				}
				if cerr := s.checkWriteAllowed(resolvedAbs, resolvedRel); cerr != nil {
					if firstErr == nil {
						firstErr = cerr
					}
					continue
				}
				if err := s.removeResolvedFile(resolvedAbs); err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
					firstErr = err
				} else {
					s.invalidateDirCachePath(resolvedAbs)
					s.invalidateCommonDirCacheForPath(resolvedAbs)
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
	s.gitDirHeadDiskCache = nil
	s.lastGitDirProbePath = ""
	s.lastGitDirProbe = gitDirProbeLookup{}
	s.workspaceCommonDirs = nil
	s.invalidateGlobalWorkspaceCommonDirCache()
	s.invalidateGlobalGitDirProbeCache()
	s.originals = make(map[string]origFileSnap)
	s.originalOrder = nil
	s.absByRel = make(map[string]string)
	s.committedOnDisk = make(map[string]bool)
	s.invalidateCommittedData()
	s.netDiffCache = make(map[string]cachedNetDiff)
	s.diffBytes = 0
	return reverted, firstErr
}
