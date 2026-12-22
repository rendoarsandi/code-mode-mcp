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

func isCleanRelPOSIX(p string) bool {
	if filepath.Separator != '/' || len(p) == 0 || p[0] == '/' || p[len(p)-1] == '/' {
		return false
	}
	segStart := 0
	for i := 0; i <= len(p); i++ {
		if i == len(p) || p[i] == '/' {
			segLen := i - segStart
			if segLen == 0 {
				return false
			}
			if segLen == 1 && p[segStart] == '.' {
				return false
			}
			if segLen == 2 && p[segStart] == '.' && p[segStart+1] == '.' {
				return false
			}
			segStart = i + 1
		}
	}
	return true
}

func isCleanAbsPOSIX(p string) bool {
	if filepath.Separator != '/' || len(p) == 0 || p[0] != '/' {
		return false
	}
	if len(p) == 1 {
		return true
	}
	return isCleanRelPOSIX(p[1:])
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
		if isCleanAbsPOSIX(rel) {
			target = rel
		} else {
			target = filepath.Clean(rel)
		}
	} else if rel == "." && isCleanAbsPOSIX(s.root) {
		target = s.root
	} else if isCleanAbsPOSIX(s.root) && isCleanRelPOSIX(rel) {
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
