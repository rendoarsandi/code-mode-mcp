package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"

	"code-mode-mcp/internal/safepath"
)

const (
	maxGitModulesWalkDepth   = 16
	maxGitModulesEntries     = 4096
	maxGitModulesConfigFiles = 256
	maxGitConfigFileBytes    = 256 * 1024
	maxGitConfigTotalBytes   = 1024 * 1024
)

func canonicalizeGitBoundary(boundaryRoot string) (string, error) {
	if boundaryRoot == "" {
		return "", nil
	}
	resolved, err := safepath.ResolveCanonicalPath(boundaryRoot)
	if err != nil {
		return "", fmt.Errorf("failed to resolve git boundary root %q: %w", boundaryRoot, err)
	}
	return resolved, nil
}

// readBoundedGitConfigFile safely reads a git config or metadata file without
// blocking on FIFOs, escaping canonicalBoundary, or exceeding per-file or
// shared total byte limits. Missing files within canonicalBoundary return
// os.ErrNotExist so callers can ignore optional targets like include.path.
func readBoundedGitConfigFile(ctx context.Context, path, canonicalBoundary string, maxFileBytes int64, remainingTotal *int64) ([]byte, error) {
	return readBoundedGitConfigFileWithFingerprint(ctx, path, canonicalBoundary, maxFileBytes, remainingTotal, nil)
}

func resolveContainedGitConfigPath(path, canonicalBoundary string, fp *gitValidationFingerprint) (string, error) {
	resolved, err := safepath.ResolveCanonicalPath(path)
	if err != nil {
		return "", fmt.Errorf("failed to resolve git config path %q: %w", path, err)
	}
	if canonicalBoundary != "" && !safepath.IsWithinRoot(canonicalBoundary, resolved) {
		return "", fmt.Errorf("git config path %q escapes workspace root %q", path, canonicalBoundary)
	}
	if fp != nil {
		if cleanPath := filepath.Clean(path); cleanPath != resolved {
			fp.recordLstat(cleanPath)
		}
	}
	return resolved, nil
}

func openContainedRegularGitConfigFile(path, resolved, canonicalBoundary string, maxFileBytes int64, fp *gitValidationFingerprint) (*os.File, os.FileInfo, error) {
	linfo, err := os.Lstat(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fp.recordAbsent(resolved)
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("failed to stat git config path %q: %w", path, err)
	}
	if !linfo.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("git config path %q is not a regular file", path)
	}
	if maxFileBytes > 0 && linfo.Size() > maxFileBytes {
		return nil, nil, fmt.Errorf("git config file %q exceeds size limit (%d bytes)", path, maxFileBytes)
	}

	var (
		f     *os.File
		finfo os.FileInfo
	)
	if canonicalBoundary != "" {
		f, finfo, err = safepath.OpenRegularFileReadOnlyContained(canonicalBoundary, resolved)
	} else {
		f, finfo, err = safepath.OpenRegularFileReadOnly(resolved)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fp.recordAbsent(resolved)
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("failed to open git config path %q: %w", path, err)
	}
	if maxFileBytes > 0 && finfo.Size() > maxFileBytes {
		_ = f.Close()
		return nil, nil, fmt.Errorf("git config file %q exceeds size limit (%d bytes)", path, maxFileBytes)
	}
	return f, finfo, nil
}

func readBoundedGitConfigStream(ctx context.Context, r io.Reader, path string, maxFileBytes int64, remainingTotal *int64) ([]byte, error) {
	limit := maxFileBytes
	if limit <= 0 {
		limit = math.MaxInt64
	}
	if remainingTotal == nil {
		unlimited := int64(math.MaxInt64)
		remainingTotal = &unlimited
	}
	if *remainingTotal <= 0 {
		return nil, fmt.Errorf("git config total size exceeds limit (%d bytes) at %q", maxGitConfigTotalBytes, path)
	}
	totalLimited := *remainingTotal <= limit
	limit = min(limit, *remainingTotal)
	if limit < math.MaxInt64 {
		r = io.LimitReader(r, limit+1)
	}

	var buf bytes.Buffer
	chunk := make([]byte, 32*1024)
	var rerr error
	for rerr == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var n int
		n, rerr = r.Read(chunk)
		buf.Write(chunk[:n])
		if int64(buf.Len()) > limit {
			if totalLimited {
				return nil, fmt.Errorf("git config total size exceeds limit (%d bytes) at %q", maxGitConfigTotalBytes, path)
			}
			return nil, fmt.Errorf("git config file %q exceeds size limit (%d bytes)", path, maxFileBytes)
		}
	}
	if rerr != io.EOF {
		return nil, fmt.Errorf("failed to read git config path %q: %w", path, rerr)
	}
	*remainingTotal -= int64(buf.Len())
	return buf.Bytes(), nil
}

func readBoundedGitConfigFileWithFingerprint(ctx context.Context, path, canonicalBoundary string, maxFileBytes int64, remainingTotal *int64, fp *gitValidationFingerprint) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resolved, err := resolveContainedGitConfigPath(path, canonicalBoundary, fp)
	if err != nil {
		return nil, err
	}
	f, linfo, err := openContainedRegularGitConfigFile(path, resolved, canonicalBoundary, maxFileBytes, fp)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	data, err := readBoundedGitConfigStream(ctx, f, path, maxFileBytes, remainingTotal)
	if err != nil {
		return nil, err
	}
	fp.recordFile(resolved, linfo)
	return data, nil
}

func collectGitModulesConfigPaths(modulesDir string, seen map[string]bool, remainingFiles int, fp *gitValidationFingerprint) []string {
	if remainingFiles <= 0 {
		return nil
	}
	info, err := os.Lstat(modulesDir)
	if err != nil {
		if fp != nil && errors.Is(err, os.ErrNotExist) {
			fp.recordAbsent(modulesDir)
		}
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		if fp != nil {
			fp.recordPathInfo(modulesDir, info)
		}
		return nil
	}
	if fp != nil {
		fp.recordDir(modulesDir, info)
	}
	var out []string
	visitedEntries := 0
	_ = filepath.WalkDir(modulesDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if p == modulesDir {
			return nil
		}
		visitedEntries++
		if visitedEntries > maxGitModulesEntries {
			return filepath.SkipAll
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(modulesDir, p)
		if err != nil {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		depth := strings.Count(rel, string(filepath.Separator)) + 1
		if depth > maxGitModulesWalkDepth {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case "objects", "refs", "logs", "hooks", "info", "branches":
				if isBareGitDir(filepath.Dir(p)) {
					return filepath.SkipDir
				}
			}
			if fp != nil {
				fp.recordLstat(p)
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		name := d.Name()
		if name != "config" && name != "config.worktree" {
			return nil
		}
		cleaned := filepath.Clean(p)
		if seen[cleaned] {
			return nil
		}
		seen[cleaned] = true
		out = append(out, cleaned)
		if len(out) >= remainingFiles {
			return filepath.SkipAll
		}
		return nil
	})
	return out
}

type gitConfigSource struct {
	path   string
	gitDir string
}

// expandGitConfigTildePath expands leading "~" or "~/" using os.UserHomeDir and
// fails closed on unsupported "~user" forms or unresolvable home directories.
// Non-tilde paths are returned unchanged so literal whitespace in quoted paths
// (e.g., include.path = " extra.cfg ") is preserved.
func expandGitConfigTildePath(pathVal, label string) (string, bool, error) {
	trimmed := strings.TrimLeft(pathVal, " \t")
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", true, fmt.Errorf("%s %q cannot resolve home directory", label, pathVal)
		}
		if trimmed == "~" {
			return home, true, nil
		}
		return filepath.Join(home, trimmed[2:]), true, nil
	}
	if strings.HasPrefix(trimmed, "~") {
		return "", true, fmt.Errorf("%s %q uses unsupported tilde user expansion", label, pathVal)
	}
	return pathVal, false, nil
}

func appendGitDirConfigSources(sources []gitConfigSource, gitDir, commonDir string, seenSources, seenModules map[string]bool, remainingModules *int, fp *gitValidationFingerprint) []gitConfigSource {
	cleanGitDir := filepath.Clean(gitDir)
	cleanCommonDir := ""
	if commonDir != "" {
		cleanCommonDir = filepath.Clean(commonDir)
	}
	addSource := func(p, owningGitDir string) {
		cleaned := filepath.Clean(p)
		key := cleaned + "\x00" + owningGitDir
		if !seenSources[key] {
			seenSources[key] = true
			sources = append(sources, gitConfigSource{path: cleaned, gitDir: owningGitDir})
		}
	}

	addSource(filepath.Join(cleanGitDir, "config"), cleanGitDir)
	if cleanCommonDir != "" {
		addSource(filepath.Join(cleanCommonDir, "config"), cleanGitDir)
	}
	addSource(filepath.Join(cleanGitDir, "config.worktree"), cleanGitDir)

	if *remainingModules > 0 {
		modPaths := collectGitModulesConfigPaths(filepath.Join(cleanGitDir, "modules"), seenModules, *remainingModules, fp)
		for _, mp := range modPaths {
			addSource(mp, filepath.Dir(mp))
		}
		*remainingModules -= len(modPaths)
	}
	if cleanCommonDir != "" && cleanCommonDir != cleanGitDir && *remainingModules > 0 {
		commonModPaths := collectGitModulesConfigPaths(filepath.Join(cleanCommonDir, "modules"), seenModules, *remainingModules, fp)
		for _, mp := range commonModPaths {
			addSource(mp, filepath.Dir(mp))
		}
		*remainingModules -= len(commonModPaths)
	}
	return sources
}

func gitDirsConfigSourcesWithFingerprint(dirs []containedGitDirs, fp *gitValidationFingerprint) []gitConfigSource {
	var sources []gitConfigSource
	seenSources := make(map[string]bool)
	seenModules := make(map[string]bool)
	remaining := maxGitModulesConfigFiles
	for _, d := range dirs {
		if d.gitDir == "" {
			continue
		}
		sources = appendGitDirConfigSources(sources, d.gitDir, d.commonDir, seenSources, seenModules, &remaining, fp)
	}
	return sources
}
