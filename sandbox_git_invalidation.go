package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"code-mode-mcp/internal/safepath"
)

func invalidateCanonicalAndCleanRoots(invalidate func(string), dirs ...string) {
	seen := make([]string, 0, len(dirs)*2)
	emit := func(p string) {
		if p == "" || slices.Contains(seen, p) {
			return
		}
		seen = append(seen, p)
		invalidate(p)
	}
	seenInput := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if d == "" {
			continue
		}
		cleanDir := filepath.Clean(d)
		if slices.Contains(seenInput, cleanDir) {
			continue
		}
		seenInput = append(seenInput, cleanDir)
		if canonDir, err := safepath.ResolveCanonicalPath(cleanDir); err == nil {
			emit(canonDir)
		}
		emit(cleanDir)
	}
}

func (s *sandbox) canonicalGitBoundaryRoot() string {
	boundary := s.gitBoundaryRoot()
	if boundary == "" {
		return ""
	}
	cleanBoundary := filepath.Clean(boundary)
	if s.realRoot != "" {
		cleanReal := filepath.Clean(s.realRoot)
		if cleanBoundary == cleanReal || (s.root != "" && cleanBoundary == filepath.Clean(s.root)) {
			return cleanReal
		}
	}
	if s.canonGitBoundarySrc == cleanBoundary && s.canonGitBoundary != "" {
		return s.canonGitBoundary
	}
	if canon, err := safepath.ResolveCanonicalPath(cleanBoundary); err == nil {
		s.canonGitBoundarySrc = cleanBoundary
		s.canonGitBoundary = canon
		return canon
	}
	return cleanBoundary
}

func (s *sandbox) collectGlobalGitInvalidationRoots(canonHintDirs, rawHintDirs []string) []string {
	roots := make([]string, 0, 4+len(canonHintDirs)+len(rawHintDirs)*2)
	add := func(p string) {
		if p == "" {
			return
		}
		cp := filepath.Clean(p)
		if !slices.Contains(roots, cp) {
			roots = append(roots, cp)
		}
	}

	var cleanRealRoot string
	if s.realRoot != "" {
		cleanRealRoot = filepath.Clean(s.realRoot)
		add(cleanRealRoot)
		if s.root != "" {
			add(s.root)
		}
	} else if s.root != "" {
		cleanRoot := filepath.Clean(s.root)
		if canonRoot, err := safepath.ResolveCanonicalPath(cleanRoot); err == nil {
			add(canonRoot)
		}
		add(cleanRoot)
	}

	if boundary := s.gitBoundaryRoot(); boundary != "" {
		add(s.canonicalGitBoundaryRoot())
		add(boundary)
	}

	for _, d := range canonHintDirs {
		if d == "" {
			continue
		}
		cp := filepath.Clean(d)
		// If cp is already canonical and within cleanRealRoot, cleanRealRoot
		// already covers all overlapping cache keys.
		if cleanRealRoot != "" && safepath.IsWithinRoot(cleanRealRoot, cp) {
			continue
		}
		add(cp)
	}

	seenRaw := make([]string, 0, len(rawHintDirs))
	for _, d := range rawHintDirs {
		if d == "" {
			continue
		}
		cp := filepath.Clean(d)
		if slices.Contains(seenRaw, cp) {
			continue
		}
		seenRaw = append(seenRaw, cp)
		if slices.Contains(roots, cp) {
			continue
		}
		if canonDir, err := safepath.ResolveCanonicalPath(cp); err == nil {
			add(canonDir)
		}
		add(cp)
	}
	return roots
}

func (s *sandbox) invalidateGlobalWorkspaceCommonDirCache(hintDirs ...string) {
	if globalWorkspaceCommonDirs.isEmpty() {
		return
	}
	if s.workspaceCommonDirs != nil && s.workspaceCommonDirs.root != "" {
		globalWorkspaceCommonDirs.invalidateRoot(s.workspaceCommonDirs.root)
	}
	boundary := s.gitBoundaryRoot()
	if boundary != "" {
		canonBoundary := s.canonicalGitBoundaryRoot()
		globalWorkspaceCommonDirs.invalidateRoot(canonBoundary)
		cleanBoundary := filepath.Clean(boundary)
		if cleanBoundary != canonBoundary {
			globalWorkspaceCommonDirs.invalidateRoot(cleanBoundary)
		}
	}
	invalidateCanonicalAndCleanRoots(globalWorkspaceCommonDirs.invalidateRoot, hintDirs...)
}

func (s *sandbox) invalidateGlobalGitValidationCache(hintDirs ...string) {
	if globalGitValidation.isEmpty() {
		return
	}
	roots := s.collectGlobalGitInvalidationRoots(nil, hintDirs)
	globalGitValidation.invalidateRoots(roots)
}

func (s *sandbox) invalidateGlobalGitValidationCacheCanonical(canonHintDirs ...string) {
	if globalGitValidation.isEmpty() {
		return
	}
	roots := s.collectGlobalGitInvalidationRoots(canonHintDirs, nil)
	globalGitValidation.invalidateRoots(roots)
}

func (s *sandbox) invalidateCommonDirCacheForPath(path string) (lstatChecked bool, isSymlink bool) {
	return s.invalidateCommonDirCacheForPathWithHint(path, false)
}

func (s *sandbox) invalidateCommonDirCacheForPathWithHint(path string, knownRegular bool) (lstatChecked bool, isSymlink bool) {
	if path == "" {
		return false, false
	}
	if s.commonDirDiskCache == nil && s.commonDirEntriesDiskCache == nil && s.workspaceCommonDirs == nil && globalWorkspaceCommonDirs.isEmpty() {
		return knownRegular, false
	}
	cp := filepath.Clean(path)
	shouldInvalidate := strings.EqualFold(filepath.Base(cp), "commondir")
	if knownRegular {
		lstatChecked = true
	} else if !shouldInvalidate {
		if info, err := os.Lstat(cp); err == nil {
			lstatChecked = true
			if info.Mode()&os.ModeSymlink != 0 {
				isSymlink = true
				shouldInvalidate = true
			}
		}
	}
	if shouldInvalidate {
		if s.commonDirDiskCache != nil {
			delete(s.commonDirDiskCache, filepath.Dir(cp))
		}
		s.workspaceCommonDirs = nil
		s.invalidateGlobalWorkspaceCommonDirCache(filepath.Dir(cp))
	}
	if s.commonDirEntriesDiskCache != nil && (isSymlink || pathTouchesGitCommonEntry(cp)) {
		s.commonDirEntriesDiskCache = nil
	}
	return lstatChecked, isSymlink
}
