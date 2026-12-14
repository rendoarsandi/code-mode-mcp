package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"code-mode-mcp/internal/safepath"
)

const (
	maxNativeReadBytes          = 16 << 20 // 16 MiB
	maxNativeCommandOutputBytes = 2 << 20  // 2 MiB
)

func openRegularFileReadOnly(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("read %s: is a directory", path)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("read %s: not a regular file", path)
	}
	return f, info, nil
}

func readRegularFileBounded(path string, maxBytes int64) ([]byte, error) {
	f, info, err := openRegularFileReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, fmt.Errorf("read %s: file size %d exceeds limit of %d bytes", path, info.Size(), maxBytes)
	}
	if maxBytes <= 0 {
		return io.ReadAll(f)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("read %s: file size exceeds limit of %d bytes", path, maxBytes)
	}
	return data, nil
}

func checkRegularWriteTarget(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("write %s: is a directory", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("write %s: not a regular file", path)
	}
	return nil
}

func writeRegularFile(path string, data []byte, perm os.FileMode) error {
	if err := checkRegularWriteTarget(path); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, perm)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	if info.IsDir() {
		_ = f.Close()
		return fmt.Errorf("write %s: is a directory", path)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return fmt.Errorf("write %s: not a regular file", path)
	}
	_, wErr := f.Write(data)
	cErr := f.Close()
	if wErr != nil {
		return wErr
	}
	return cErr
}

type cappedOutputBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	maxSize int
	total   int
}

func (b *cappedOutputBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.total += len(p)
	if b.buf.Len() < b.maxSize {
		remain := b.maxSize - b.buf.Len()
		if len(p) <= remain {
			b.buf.Write(p)
		} else {
			b.buf.Write(p[:remain])
		}
	}
	return len(p), nil
}

func (b *cappedOutputBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.total > b.maxSize {
		return fmt.Sprintf("%s\n... [output truncated at %d bytes; %d total bytes]", b.buf.String(), b.maxSize, b.total)
	}
	return b.buf.String()
}

// NativeWorkspace executes standard single-purpose agent tools (read_file, grep,
// glob, edit_file, write_file, run_command) jailed to a root directory.
// Used both as the realistic baseline for offline token benchmarks and as the
// native tool executor in the live A/B agent harness.
type NativeWorkspace struct {
	Root string
}

func NewNativeWorkspace(root string) (*NativeWorkspace, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	realRoot, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	return &NativeWorkspace{Root: realRoot}, nil
}

func (w *NativeWorkspace) realRoot() (string, error) {
	abs, err := filepath.Abs(w.Root)
	if err != nil {
		return "", err
	}
	realRoot, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	return realRoot, nil
}

func (w *NativeWorkspace) resolve(rel string) (string, error) {
	realRoot, err := w.realRoot()
	if err != nil {
		return "", fmt.Errorf("path %q escapes workspace root", rel)
	}
	if rel == "" {
		return realRoot, nil
	}
	var candidate string
	if filepath.IsAbs(rel) {
		candidate = filepath.Clean(rel)
	} else {
		candidate = filepath.Clean(filepath.Join(realRoot, rel))
	}
	resolvedTarget, err := safepath.ResolveCanonicalPath(candidate)
	if err != nil {
		return "", fmt.Errorf("path %q escapes workspace root", rel)
	}
	relToRoot, err := filepath.Rel(realRoot, resolvedTarget)
	if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes workspace root", rel)
	}
	return resolvedTarget, nil
}

// ReadFile mimics standard agent read_file output (1-based numbered lines,
// capped at 800 lines per read).
func (w *NativeWorkspace) ReadFile(rel string, startLine, endLine int) (string, error) {
	full, err := w.resolve(rel)
	if err != nil {
		return "", err
	}
	data, err := readRegularFileBounded(full, maxNativeReadBytes)
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	total := len(lines)
	if startLine <= 0 {
		startLine = 1
	}
	if endLine <= 0 || endLine > total {
		endLine = total
	}
	if endLine-startLine+1 > 800 {
		endLine = startLine + 799
	}
	if startLine > total {
		return fmt.Sprintf("File %s has %d lines (requested start %d)", rel, total, startLine), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Showing lines %d-%d of %d (%s)\n", startLine, endLine, total, rel)
	for i := startLine; i <= endLine; i++ {
		fmt.Fprintf(&b, "%d: %s\n", i, lines[i-1])
	}
	return b.String(), nil
}

// Glob lists workspace files matching an optional suffix/substring or glob pattern.
func (w *NativeWorkspace) Glob(pattern string) (string, error) {
	realRoot, err := w.realRoot()
	if err != nil {
		return "", err
	}
	var files []string
	err = filepath.WalkDir(realRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(realRoot, path)
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			resolved, err := w.resolve(rel)
			if err != nil {
				return nil
			}
			info, err := os.Stat(resolved)
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
		} else if !d.Type().IsRegular() {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if pattern == "" || pattern == "*" || pattern == "**/*" || matchSimpleGlob(pattern, rel) {
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	slices.Sort(files)
	return strings.Join(files, "\n"), nil
}

func matchSimpleGlob(pattern, rel string) bool {
	pattern = filepath.ToSlash(pattern)
	if sub, ok := strings.CutPrefix(pattern, "**/"); ok {
		if ok, _ := filepath.Match(sub, filepath.Base(rel)); ok {
			return true
		}
		if ok, _ := filepath.Match(sub, rel); ok {
			return true
		}
		return false
	}
	if strings.Contains(pattern, "**") {
		parts := strings.Split(pattern, "**")
		if len(parts) == 2 {
			prefix := strings.TrimSuffix(parts[0], "/")
			suffix := strings.TrimPrefix(parts[1], "/")
			if prefix != "" && !strings.HasPrefix(rel, prefix) {
				return false
			}
			if suffix == "" {
				return true
			}
			if ok, _ := filepath.Match(suffix, filepath.Base(rel)); ok {
				return true
			}
			return strings.HasSuffix(rel, strings.TrimPrefix(suffix, "*"))
		}
	}
	if ok, _ := filepath.Match(pattern, rel); ok {
		return true
	}
	if ok, _ := filepath.Match(pattern, filepath.Base(rel)); ok {
		return true
	}
	return false
}

// Grep searches matching lines across workspace files.
func (w *NativeWorkspace) Grep(regexPattern, fileGlob string, maxHits int) (string, error) {
	re, err := regexp.Compile(regexPattern)
	if err != nil {
		return "", err
	}
	if maxHits <= 0 {
		maxHits = 200
	}
	listStr, err := w.Glob(fileGlob)
	if err != nil {
		return "", err
	}
	var hits []string
	for _, rel := range strings.Split(listStr, "\n") {
		if rel == "" {
			continue
		}
		full, err := w.resolve(rel)
		if err != nil {
			continue
		}
		data, err := readRegularFileBounded(full, maxNativeReadBytes)
		if err != nil {
			continue
		}
		lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
		for idx, line := range lines {
			if re.MatchString(line) {
				hits = append(hits, fmt.Sprintf("%s:%d:%s", rel, idx+1, line))
				if len(hits) >= maxHits {
					break
				}
			}
		}
		if len(hits) >= maxHits {
			break
		}
	}
	if len(hits) == 0 {
		return "(no matches)", nil
	}
	return strings.Join(hits, "\n"), nil
}

// EditFile performs exact target->replacement substitution (all occurrences if replaceAll,
// otherwise requires a unique match).
func (w *NativeWorkspace) EditFile(rel, target, replacement string, replaceAll bool) (string, error) {
	full, err := w.resolve(rel)
	if err != nil {
		return "", err
	}
	data, err := readRegularFileBounded(full, maxNativeReadBytes)
	if err != nil {
		return "", err
	}
	src := string(data)
	count := strings.Count(src, target)
	if count == 0 {
		return "", fmt.Errorf("target not found in %s", rel)
	}
	if !replaceAll && count > 1 {
		return "", fmt.Errorf("target matched %d times in %s (provide more context or set replaceAll=true)", count, rel)
	}
	var updated string
	if replaceAll {
		updated = strings.ReplaceAll(src, target, replacement)
	} else {
		updated = strings.Replace(src, target, replacement, 1)
	}
	if err := writeRegularFile(full, []byte(updated), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("Edited %s (%d replacement(s))", rel, count), nil
}

// WriteFile writes full content to a file inside the workspace.
func (w *NativeWorkspace) WriteFile(rel, content string) (string, error) {
	full, err := w.resolve(rel)
	if err != nil {
		return "", err
	}
	if err := checkRegularWriteTarget(full); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return "", err
	}
	if err := writeRegularFile(full, []byte(content), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("Wrote %s (%d bytes)", rel, len(content)), nil
}

// RunCommand runs a shell command inside the workspace with a timeout.
func (w *NativeWorkspace) RunCommand(command string, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = w.Root
	buf := &cappedOutputBuffer{maxSize: maxNativeCommandOutputBytes}
	cmd.Stdout = buf
	cmd.Stderr = buf
	err := cmd.Run()
	out := buf.String()
	if err != nil {
		return fmt.Sprintf("exit error: %v\n%s", err, out), nil
	}
	return fmt.Sprintf("exit 0\n%s", out), nil
}

// Dispatch executes a native tool by name with JSON arguments (used by live harness).
func (w *NativeWorkspace) Dispatch(name string, args map[string]any) (string, bool) {
	strArg := func(k string) string {
		if v, ok := args[k].(string); ok {
			return v
		}
		return ""
	}
	intArg := func(k string) int {
		switch v := args[k].(type) {
		case float64:
			return int(v)
		case int:
			return v
		case json.Number:
			n, _ := v.Int64()
			return int(n)
		}
		return 0
	}
	boolArg := func(k string) bool {
		if v, ok := args[k].(bool); ok {
			return v
		}
		return false
	}

	var (
		out string
		err error
	)
	switch name {
	case "read_file":
		out, err = w.ReadFile(strArg("path"), intArg("startLine"), intArg("endLine"))
	case "glob":
		out, err = w.Glob(strArg("pattern"))
	case "grep":
		out, err = w.Grep(strArg("pattern"), strArg("glob"), intArg("maxHits"))
	case "edit_file":
		out, err = w.EditFile(strArg("path"), strArg("target"), strArg("replacement"), boolArg("replaceAll"))
	case "write_file":
		out, err = w.WriteFile(strArg("path"), strArg("content"))
	case "run_command":
		out, err = w.RunCommand(strArg("command"), 45*time.Second)
	default:
		return fmt.Sprintf("unknown native tool: %s", name), true
	}
	if err != nil {
		return fmt.Sprintf("error: %v", err), true
	}
	return out, false
}

// NativeToolSchemas returns JSON tool definitions for LLM providers.
func NativeToolSchemas() []ToolDef {
	return []ToolDef{
		{
			Name:        "read_file",
			Description: "Read a file from the workspace with 1-based line numbers (optional startLine/endLine).",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":      map[string]any{"type": "string", "description": "Workspace-relative file path"},
					"startLine": map[string]any{"type": "integer", "description": "Optional 1-based start line"},
					"endLine":   map[string]any{"type": "integer", "description": "Optional 1-based end line"},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:        "glob",
			Description: "List files in the workspace matching an optional glob pattern.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern": map[string]any{"type": "string", "description": "Glob pattern such as '**/*.go'"},
				},
			},
		},
		{
			Name:        "grep",
			Description: "Search for a regular expression across files in the workspace.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern": map[string]any{"type": "string", "description": "Regular expression pattern"},
					"glob":    map[string]any{"type": "string", "description": "Optional file glob filter"},
					"maxHits": map[string]any{"type": "integer", "description": "Maximum matches to return"},
				},
				"required": []string{"pattern"},
			},
		},
		{
			Name:        "edit_file",
			Description: "Replace exact target text in a file with replacement text.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":        map[string]any{"type": "string"},
					"target":      map[string]any{"type": "string"},
					"replacement": map[string]any{"type": "string"},
					"replaceAll":  map[string]any{"type": "boolean"},
				},
				"required": []string{"path", "target", "replacement"},
			},
		},
		{
			Name:        "write_file",
			Description: "Create or overwrite a file in the workspace.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":    map[string]any{"type": "string"},
					"content": map[string]any{"type": "string"},
				},
				"required": []string{"path", "content"},
			},
		},
		{
			Name:        "run_command",
			Description: "Execute a shell command in the workspace directory.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{"type": "string"},
				},
				"required": []string{"command"},
			},
		},
	}
}
