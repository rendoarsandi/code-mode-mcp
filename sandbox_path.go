package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"

	"code-mode-mcp/internal/safepath"
)

// validateFilesMapPath rejects mis-serialized or malformed keys in the top-level
// code_exec `files` map (e.g. literal double quotes emitted by tool-call serializers
// around keys containing '/', control characters, or empty/whitespace-only keys).
func validateFilesMapPath(relPath string) error {
	if strings.TrimSpace(relPath) == "" {
		return errors.New("empty path is not allowed")
	}
	for _, r := range relPath {
		if r == '"' {
			return errors.New(`path contains literal double quote '"' (likely a mis-serialized map key; pass raw contents via simple vars keys like vars.a + fs.write("path/to/file", vars.a) instead)`)
		}
		if unicode.IsControl(r) {
			return fmt.Errorf("path contains control character %U", r)
		}
	}
	return nil
}

func (s *sandbox) resolvePath(rel string) (string, string, error) {
	if s.resolveHook != nil {
		s.resolveHook()
	}
	if rel == "" {
		rel = "."
	}
	var target string
	if filepath.IsAbs(rel) {
		if safepath.IsCleanAbsPath(rel) {
			target = rel
		} else {
			target = filepath.Clean(rel)
		}
	} else if rel == "." && safepath.IsCleanAbsPath(s.root) {
		target = s.root
	} else if safepath.IsCleanAbsPath(s.root) && safepath.IsCleanRelPath(rel) {
		if s.root == "/" {
			target = "/" + rel
		} else {
			target = s.root + "/" + rel
		}
	} else {
		target = filepath.Join(s.root, rel)
	}
	// Resolve symlinks on root (using cached realRoot when already canonicalized) and fail closed.
	realRoot := s.realRoot
	if realRoot == "" {
		var err error
		realRoot, err = filepath.EvalSymlinks(s.root)
		if err != nil {
			return "", "", fmt.Errorf("failed to resolve workspace root %q: %w", s.root, err)
		}
	}
	checkPath, err := safepath.ResolveCanonicalPathWithCache(realRoot, target, &s.dirCache)
	if err != nil {
		return "", "", fmt.Errorf("failed to resolve path %q: %w", rel, err)
	}

	relOut, ok := safepath.RelWithinRoot(realRoot, checkPath)
	if !ok {
		return "", "", fmt.Errorf("path %q escapes workspace root %q", rel, s.root)
	}
	return checkPath, filepath.ToSlash(relOut), nil
}
