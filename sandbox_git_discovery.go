package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"code-mode-mcp/internal/safepath"
)

func isBareGitDir(dir string) bool {
	headInfo, err := os.Stat(filepath.Join(dir, "HEAD"))
	if err != nil || headInfo.IsDir() {
		return false
	}
	if objInfo, err := os.Stat(filepath.Join(dir, "objects")); err == nil && objInfo.IsDir() {
		return true
	}
	if commonDir, ok := resolveGitCommonDir(dir); ok {
		if objInfo, err := os.Stat(filepath.Join(commonDir, "objects")); err == nil && objInfo.IsDir() {
			return true
		}
	}
	return false
}

func isBareGitDirWithCommonDir(dir string) bool {
	headInfo, err := os.Stat(filepath.Join(dir, "HEAD"))
	if err != nil || headInfo.IsDir() {
		return false
	}
	cdInfo, err := os.Stat(filepath.Join(dir, "commondir"))
	if err != nil || cdInfo.IsDir() {
		return false
	}
	return true
}

type containedGitDirs struct {
	gitDir    string
	commonDir string
}

type gitDirDiscoveryState struct {
	ctx               context.Context
	boundary          string
	remainingTotal    *int64
	fp                *gitValidationFingerprint
	results           []containedGitDirs
	seenGitDirs       map[string]bool
	visitedAlternates map[string]bool
	visitedDirs       map[string]bool
	visitedEntries    int
}

func (st *gitDirDiscoveryState) resolveCommonDir(cleanGitDir string) (string, error) {
	commondirPath := filepath.Join(cleanGitDir, "commondir")
	commondirBytes, err := readBoundedGitConfigFileWithFingerprint(st.ctx, commondirPath, st.boundary, maxGitConfigFileBytes, st.remainingTotal, st.fp)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	commonTarget := firstLineTrimCRLF(commondirBytes)
	if commonTarget == "" {
		return "", nil
	}
	if !filepath.IsAbs(commonTarget) {
		commonTarget = filepath.Join(cleanGitDir, commonTarget)
	}
	resolvedCommon, err := safepath.ResolveCanonicalPath(commonTarget)
	if err != nil {
		return "", fmt.Errorf("failed to resolve git commondir target %q: %w", commonTarget, err)
	}
	if st.boundary != "" && !safepath.IsWithinRoot(st.boundary, resolvedCommon) {
		return "", fmt.Errorf("git commondir %q escapes workspace root %q", resolvedCommon, st.boundary)
	}
	if st.fp != nil {
		st.fp.recordResolvedPath(commonTarget, resolvedCommon)
	}
	return resolvedCommon, nil
}

func (st *gitDirDiscoveryState) validateDirContainment(dir string) error {
	if err := validateGitMetadataContainment(st.ctx, dir, st.boundary, &st.visitedEntries, st.visitedDirs, st.fp); err != nil {
		return err
	}
	return validateGitObjectsContainment(st.ctx, dir, st.boundary, st.remainingTotal, st.visitedAlternates, &st.visitedEntries, st.visitedDirs, st.fp)
}

func (st *gitDirDiscoveryState) addAndValidateCandidate(candidateGitDir string) (bool, error) {
	cleanGitDir := filepath.Clean(candidateGitDir)
	if st.seenGitDirs[cleanGitDir] {
		return false, nil
	}
	st.seenGitDirs[cleanGitDir] = true
	if st.fp != nil {
		st.fp.recordLstat(cleanGitDir)
	}

	commonDir, err := st.resolveCommonDir(cleanGitDir)
	if err != nil {
		return false, err
	}

	if err := st.validateDirContainment(cleanGitDir); err != nil {
		return false, err
	}
	if commonDir != "" && commonDir != cleanGitDir {
		if err := st.validateDirContainment(commonDir); err != nil {
			return false, err
		}
	}

	st.results = append(st.results, containedGitDirs{
		gitDir:    cleanGitDir,
		commonDir: commonDir,
	})

	return isValidGitDir(st.ctx, cleanGitDir, commonDir, st.boundary, st.remainingTotal, st.fp)
}

func recordBareGitMarker(fp *gitValidationFingerprint, path string) (os.FileInfo, bool) {
	if fp == nil || fp.overflow || path == "" {
		return nil, false
	}
	cleanPath := filepath.Clean(path)
	info, err := os.Lstat(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fp.recordAbsent(cleanPath)
			return nil, false
		}
		fp.markUncacheable()
		return nil, false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		fp.markUncacheable()
		return nil, false
	}
	fp.recordPathInfo(cleanPath, info)
	return info, true
}

func recordNonBareGitDirMarkers(fp *gitValidationFingerprint, dir string) {
	if fp == nil || fp.overflow {
		return
	}
	headInfo, ok := recordBareGitMarker(fp, filepath.Join(dir, "HEAD"))
	if !ok || headInfo.IsDir() {
		return
	}
	if objInfo, ok := recordBareGitMarker(fp, filepath.Join(dir, "objects")); ok && objInfo.IsDir() {
		fp.markUncacheable()
		return
	}
	if cdInfo, ok := recordBareGitMarker(fp, filepath.Join(dir, "commondir")); ok && !cdInfo.IsDir() {
		fp.markUncacheable()
	}
}

func (st *gitDirDiscoveryState) inspectDir(dir string) (bool, error) {
	foundValid := false

	dotGit := filepath.Join(dir, ".git")
	if _, lerr := os.Lstat(dotGit); lerr == nil {
		resolved, rerr := resolveContainedGitDirPath(st.ctx, dotGit, st.boundary, st.remainingTotal, st.fp)
		if rerr != nil {
			return false, rerr
		}
		if resolved != "" {
			valid, verr := st.addAndValidateCandidate(resolved)
			if verr != nil {
				return false, verr
			}
			if valid {
				foundValid = true
			}
		}
	} else if errors.Is(lerr, os.ErrNotExist) {
		if st.fp != nil {
			st.fp.recordAbsent(dotGit)
		}
	} else {
		return false, fmt.Errorf("failed to stat %q: %w", dotGit, lerr)
	}

	if isBareGitDir(dir) || isBareGitDirWithCommonDir(dir) {
		valid, verr := st.addAndValidateCandidate(dir)
		if verr != nil {
			return false, verr
		}
		if valid {
			foundValid = true
		}
	} else if st.fp != nil {
		recordNonBareGitDirMarkers(st.fp, dir)
	}

	return foundValid, nil
}

func resolveContainedGitDirsWithFingerprint(ctx context.Context, startDir, boundaryRoot string, remainingTotal *int64, fp *gitValidationFingerprint) ([]containedGitDirs, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(startDir) == "" {
		return nil, nil
	}
	boundary, err := canonicalizeGitBoundary(boundaryRoot)
	if err != nil {
		return nil, err
	}
	dir, err := safepath.ResolveCanonicalPath(startDir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve git start directory %q: %w", startDir, err)
	}

	st := &gitDirDiscoveryState{
		ctx:               ctx,
		boundary:          boundary,
		remainingTotal:    remainingTotal,
		fp:                fp,
		seenGitDirs:       make(map[string]bool),
		visitedAlternates: make(map[string]bool),
		visitedDirs:       make(map[string]bool),
	}

	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if boundary != "" && !safepath.IsWithinRoot(boundary, dir) {
			break
		}
		foundValid, err := st.inspectDir(dir)
		if err != nil {
			return nil, err
		}
		if boundary == "" && foundValid {
			break
		}
		if boundary != "" && dir == boundary {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return st.results, nil
}
