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
	// Resolve symlinks on root (using cached realRoot when already canonicalized) and fail closed.
	realRoot := s.realRoot
	if realRoot == "" {
		var err error
		realRoot, err = filepath.EvalSymlinks(s.root)
		if err != nil {
			return "", "", fmt.Errorf("failed to resolve workspace root %q: %w", s.root, err)
		}
	}
	if !safepath.IsCleanAbsPath(realRoot) {
		realRoot = filepath.Clean(realRoot)
	}
	cleanRoot := s.root
	if !safepath.IsCleanAbsPath(cleanRoot) {
		cleanRoot = filepath.Clean(s.root)
	}

	var target string
	if rel == "." {
		target = realRoot
	} else if !filepath.IsAbs(rel) && safepath.IsCleanRelPath(rel) && safepath.IsCleanAbsPath(realRoot) {
		if realRoot == "/" {
			target = "/" + rel
		} else {
			target = realRoot + "/" + rel
		}
	} else {
		if filepath.IsAbs(rel) {
			if safepath.IsCleanAbsPath(rel) {
				target = rel
			} else {
				target = filepath.Clean(rel)
			}
		} else {
			target = filepath.Join(cleanRoot, rel)
		}
		// Lexical containment pre-check before any host filesystem syscall.
		// Rewrite valid targets rooted under a symlinked s.root to realRoot
		// so canonical directory caching remains active.
		if !safepath.IsWithinRoot(realRoot, target) {
			if cleanRoot == realRoot {
				return "", "", fmt.Errorf("path %q escapes workspace root %q", rel, s.root)
			}
			relFromRoot, ok := safepath.RelWithinRoot(cleanRoot, target)
			if !ok {
				return "", "", fmt.Errorf("path %q escapes workspace root %q", rel, s.root)
			}
			if relFromRoot == "." {
				target = realRoot
			} else {
				target = filepath.Join(realRoot, relFromRoot)
			}
		}
	}

	checkPath, err := safepath.ResolveCanonicalPathWithinRootWithCache(realRoot, target, &s.dirCache)
	if err != nil {
		if errors.Is(err, safepath.ErrPathEscapesRoot) {
			return "", "", fmt.Errorf("path %q escapes workspace root %q", rel, s.root)
		}
		return "", "", fmt.Errorf("failed to resolve path %q: %w", rel, err)
	}

	relOut, ok := safepath.RelWithinRoot(realRoot, checkPath)
	if !ok {
		return "", "", fmt.Errorf("path %q escapes workspace root %q", rel, s.root)
	}
	return checkPath, filepath.ToSlash(relOut), nil
}
