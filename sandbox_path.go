package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"code-mode-mcp/internal/safepath"
)

// StagedFiles maps workspace-relative paths to staged file contents.
// It unmarshals from either the canonical array form:
//
//	[{"path": "dir/file.go", "content": "..."}]
//
// (which avoids '/' in JSON object keys for tool-call serializers)
// or the legacy object-map form:
//
//	{"dir/file.go": "..."}
//
// while strictly rejecting null or non-string values so malformed payloads
// never silently create empty placeholder files on disk.
type StagedFiles map[string]string

// UnmarshalJSON decodes either [{path, content}] or {path: content} into StagedFiles.
func (f *StagedFiles) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = nil
		return nil
	}
	switch trimmed[0] {
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return fmt.Errorf("files: invalid array: %w", err)
		}
		out := make(StagedFiles, len(items))
		for i, rawItem := range items {
			itemTrim := bytes.TrimSpace(rawItem)
			if len(itemTrim) == 0 || itemTrim[0] != '{' {
				return fmt.Errorf("files[%d]: expected {\"path\",\"content\"} object", i)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(itemTrim, &fields); err != nil {
				return fmt.Errorf("files[%d]: invalid object: %w", i, err)
			}
			for _, k := range slices.Sorted(maps.Keys(fields)) {
				if k != "path" && k != "content" {
					return fmt.Errorf("files[%d]: unknown field %q (valid: path, content)", i, k)
				}
			}
			rawPath, hasPath := fields["path"]
			if !hasPath || bytes.Equal(bytes.TrimSpace(rawPath), []byte("null")) {
				return fmt.Errorf("files[%d]: missing non-null string field \"path\"", i)
			}
			var relPath string
			if err := json.Unmarshal(rawPath, &relPath); err != nil {
				return fmt.Errorf("files[%d].path: must be a string (%w)", i, err)
			}
			rawContent, hasContent := fields["content"]
			if !hasContent || bytes.Equal(bytes.TrimSpace(rawContent), []byte("null")) {
				return fmt.Errorf("files[%d] (%q): missing non-null string field \"content\"", i, relPath)
			}
			var content string
			if err := json.Unmarshal(rawContent, &content); err != nil {
				return fmt.Errorf("files[%d].content (%q): must be a string (%w)", i, relPath, err)
			}
			if _, dup := out[relPath]; dup {
				return fmt.Errorf("files[%d]: duplicate path %q", i, relPath)
			}
			out[relPath] = content
		}
		*f = out
		return nil
	case '{':
		var rawMap map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &rawMap); err != nil {
			return fmt.Errorf("files: invalid map: %w", err)
		}
		out := make(StagedFiles, len(rawMap))
		for _, k := range slices.Sorted(maps.Keys(rawMap)) {
			valTrim := bytes.TrimSpace(rawMap[k])
			if bytes.Equal(valTrim, []byte("null")) {
				return fmt.Errorf(`files[%q]: value is null (expected string; avoid '/' in map keys — pass raw contents via files: [{"path":"...","content":"..."}] or vars: { src: "..." } + fs.write("...", vars.src))`, k)
			}
			var content string
			if err := json.Unmarshal(valTrim, &content); err != nil {
				return fmt.Errorf("files[%q]: value must be a string (%w)", k, err)
			}
			out[k] = content
		}
		*f = out
		return nil
	default:
		return errors.New(`files must be an array of {"path","content"} objects or a {"path":"content"} string map`)
	}
}

// validateFilesMapPath rejects mis-serialized or malformed keys in the top-level
// code_exec `files` map (e.g. literal double quotes emitted by tool-call serializers
// around keys containing '/', control characters, or empty/whitespace-only keys).
func validateFilesMapPath(relPath string) error {
	if strings.TrimSpace(relPath) == "" {
		return errors.New("empty path is not allowed")
	}
	for _, r := range relPath {
		if r == '"' {
			return errors.New(`path contains literal double quote '"' (likely a mis-serialized map key; pass raw contents via files: [{"path":"...","content":"..."}] or vars: { src: "..." } + fs.write("path/to/file", vars.src) instead)`)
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
