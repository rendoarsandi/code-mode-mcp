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

// StagedEdit describes a single declarative edit applied via top-level code_exec `edits`.
// Supports exact/replaceAll/wholeWord target-replacement matching (aliases old/new,
// find/replace, all) or 1-based inclusive line-range replacement via startLine/endLine.
type StagedEdit struct {
	Path            string `json:"path"`
	Target          string `json:"target,omitempty"`
	Replacement     string `json:"replacement"`
	ReplaceAll      bool   `json:"replaceAll,omitempty"`
	WholeWord       bool   `json:"wholeWord,omitempty"`
	Optional        bool   `json:"optional,omitempty"`
	Soft            bool   `json:"soft,omitempty"`
	hasSoft         bool
	ExpectCount     int    `json:"expectCount,omitempty"`
	MaxReplacements int    `json:"maxReplacements,omitempty"`
	StartLine       int    `json:"startLine,omitempty"`
	EndLine         int    `json:"endLine,omitempty"`
	ExpectStart     string `json:"expectStart,omitempty"`
	ExpectEnd       string `json:"expectEnd,omitempty"`
}

// UnmarshalJSON strictly decodes a StagedEdit object, rejecting unknown fields
// and non-string/null required values so malformed edits never silently no-op.
func (e *StagedEdit) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New(`expected {"path","target","replacement"} or {"path","startLine","endLine","replacement"} object`)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return fmt.Errorf("invalid edit object: %w", err)
	}
	validKeys := map[string]bool{
		"path": true, "target": true, "old": true, "find": true,
		"replacement": true, "new": true, "replace": true,
		"replaceAll": true, "all": true, "wholeWord": true,
		"optional": true, "soft": true,
		"expectCount": true, "maxReplacements": true,
		"startLine": true, "endLine": true,
		"expectStart": true, "expectEnd": true,
	}
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		if !validKeys[k] {
			return fmt.Errorf("unknown field %q", k)
		}
	}
	var out StagedEdit
	readStr := func(keys ...string) (string, bool, error) {
		var (
			val   string
			found bool
		)
		for _, k := range keys {
			raw, ok := fields[k]
			if !ok {
				continue
			}
			rt := bytes.TrimSpace(raw)
			if bytes.Equal(rt, []byte("null")) {
				return "", false, fmt.Errorf("field %q must not be null", k)
			}
			var s string
			if err := json.Unmarshal(rt, &s); err != nil {
				return "", false, fmt.Errorf("field %q must be a string (%w)", k, err)
			}
			if !found {
				val = s
				found = true
			}
		}
		return val, found, nil
	}
	readBool := func(keys ...string) (bool, error) {
		var (
			val   bool
			found bool
		)
		for _, k := range keys {
			raw, ok := fields[k]
			if !ok {
				continue
			}
			rt := bytes.TrimSpace(raw)
			if bytes.Equal(rt, []byte("null")) {
				return false, fmt.Errorf("field %q must not be null", k)
			}
			var b bool
			if err := json.Unmarshal(rt, &b); err != nil {
				return false, fmt.Errorf("field %q must be a boolean (%w)", k, err)
			}
			if !found {
				val = b
				found = true
			}
		}
		return val, nil
	}
	readInt := func(key string) (int, bool, error) {
		raw, ok := fields[key]
		if !ok {
			return 0, false, nil
		}
		rt := bytes.TrimSpace(raw)
		if bytes.Equal(rt, []byte("null")) {
			return 0, false, fmt.Errorf("field %q must not be null", key)
		}
		var n int
		if err := json.Unmarshal(rt, &n); err != nil {
			return 0, false, fmt.Errorf("field %q must be an integer (%w)", key, err)
		}
		return n, true, nil
	}

	p, hasPath, err := readStr("path")
	if err != nil {
		return err
	}
	if !hasPath || strings.TrimSpace(p) == "" {
		return errors.New(`missing non-empty string field "path"`)
	}
	if err := validateFilesMapPath(p); err != nil {
		return err
	}
	out.Path = strings.TrimSpace(p)

	rep, hasRep, err := readStr("replacement", "new", "replace")
	if err != nil {
		return err
	}
	if !hasRep {
		return errors.New(`missing non-null string field "replacement"`)
	}
	out.Replacement = rep

	tgt, hasTgt, err := readStr("target", "old", "find")
	if err != nil {
		return err
	}
	sl, hasSL, err := readInt("startLine")
	if err != nil {
		return err
	}
	el, hasEL, err := readInt("endLine")
	if err != nil {
		return err
	}
	if out.Optional, err = readBool("optional"); err != nil {
		return err
	}
	if _, ok := fields["soft"]; ok {
		out.hasSoft = true
	}
	if out.Soft, err = readBool("soft"); err != nil {
		return err
	}

	if hasSL || hasEL {
		if hasTgt {
			return errors.New("cannot combine target with startLine/endLine")
		}
		if !hasSL || !hasEL || sl < 1 || el < sl {
			return errors.New("startLine and endLine must satisfy 1 <= startLine <= endLine")
		}
		for _, k := range []string{"replaceAll", "all", "wholeWord", "expectCount", "maxReplacements"} {
			if _, ok := fields[k]; ok {
				return fmt.Errorf("field %q cannot be used with startLine/endLine", k)
			}
		}
		out.StartLine = sl
		out.EndLine = el
		if s, _, err := readStr("expectStart"); err != nil {
			return err
		} else {
			out.ExpectStart = s
		}
		if s, _, err := readStr("expectEnd"); err != nil {
			return err
		} else {
			out.ExpectEnd = s
		}
	} else {
		if !hasTgt || tgt == "" {
			return errors.New(`missing non-empty string field "target" (or specify startLine/endLine)`)
		}
		for _, k := range []string{"expectStart", "expectEnd"} {
			if _, ok := fields[k]; ok {
				return fmt.Errorf("field %q cannot be used with target edits (requires startLine/endLine)", k)
			}
		}
		out.Target = tgt
		if out.ReplaceAll, err = readBool("replaceAll", "all"); err != nil {
			return err
		}
		if out.WholeWord, err = readBool("wholeWord"); err != nil {
			return err
		}
		if n, ok, err := readInt("expectCount"); err != nil {
			return err
		} else if ok {
			if n < 0 {
				return errors.New("expectCount must be >= 0")
			}
			out.ExpectCount = n
		}
		if n, ok, err := readInt("maxReplacements"); err != nil {
			return err
		} else if ok {
			if n < 0 {
				return errors.New("maxReplacements must be >= 0")
			}
			out.MaxReplacements = n
		}
	}
	*e = out
	return nil
}

func (s *sandbox) canUseOpenFirst() bool {
	return s.pinnedRoot != nil && s.pinnedRoot.SupportsAtomicSingleWalk() && s.resolveHook == nil && s.realRoot != ""
}

// resolveLexicalPath cleans rel against s.realRoot without issuing any
// filesystem syscalls and fails closed on workspace root escapes. Callers
// using this helper must open the resulting path through an atomic single-walk
// pinned root (openat2 with RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS) and fall back
// to resolvePath on symlink/boundary errors.
func (s *sandbox) resolveLexicalPath(rel string) (string, string, error) {
	if rel == "" {
		rel = "."
	}
	realRoot := s.realRoot
	if realRoot == "" {
		return "", "", fmt.Errorf("failed to resolve workspace root %q: canonical root unavailable", s.root)
	}
	realRootClean := safepath.IsCleanAbsPath(realRoot)
	if !realRootClean {
		realRoot = filepath.Clean(realRoot)
		realRootClean = safepath.IsCleanAbsPath(realRoot)
		if filepath.Separator == '/' && !realRootClean {
			return "", "", fmt.Errorf("path %q escapes workspace root %q", rel, s.root)
		}
	}

	if rel == "." {
		return realRoot, ".", nil
	}
	if realRootClean && safepath.IsCleanRelPath(rel) {
		if realRoot == "/" {
			return "/" + rel, rel, nil
		}
		return realRoot + "/" + rel, rel, nil
	}

	cleanRoot := s.root
	if !safepath.IsCleanAbsPath(cleanRoot) {
		cleanRoot = filepath.Clean(s.root)
	}
	var target string
	if filepath.IsAbs(rel) {
		if safepath.IsCleanAbsPath(rel) {
			target = rel
		} else {
			target = filepath.Clean(rel)
		}
	} else {
		target = filepath.Join(cleanRoot, rel)
	}
	relOut, ok := safepath.RelWithinRoot(realRoot, target)
	if !ok {
		if cleanRoot == realRoot {
			return "", "", fmt.Errorf("path %q escapes workspace root %q", rel, s.root)
		}
		relFromRoot, okRoot := safepath.RelWithinRoot(cleanRoot, target)
		if !okRoot {
			return "", "", fmt.Errorf("path %q escapes workspace root %q", rel, s.root)
		}
		relOut = relFromRoot
		if relFromRoot == "." {
			target = realRoot
		} else {
			target = filepath.Join(realRoot, relFromRoot)
		}
	}
	return target, filepath.ToSlash(relOut), nil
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
	realRootClean := safepath.IsCleanAbsPath(realRoot)
	if !realRootClean {
		realRoot = filepath.Clean(realRoot)
		realRootClean = safepath.IsCleanAbsPath(realRoot)
		if filepath.Separator == '/' && !realRootClean {
			return "", "", fmt.Errorf("path %q escapes workspace root %q", rel, s.root)
		}
	}

	var target string
	if rel == "." {
		target = realRoot
	} else if realRootClean && safepath.IsCleanRelPath(rel) {
		if realRoot == "/" {
			target = "/" + rel
		} else {
			target = realRoot + "/" + rel
		}
	} else {
		cleanRoot := s.root
		if !safepath.IsCleanAbsPath(cleanRoot) {
			cleanRoot = filepath.Clean(s.root)
		}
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

	checkPath, relOut, err := safepath.ResolveCleanPathWithinRootWithCache(realRoot, target, &s.dirCache)
	if err != nil {
		if errors.Is(err, safepath.ErrPathEscapesRoot) {
			return "", "", fmt.Errorf("path %q escapes workspace root %q", rel, s.root)
		}
		return "", "", fmt.Errorf("failed to resolve path %q: %w", rel, err)
	}
	return checkPath, filepath.ToSlash(relOut), nil
}
