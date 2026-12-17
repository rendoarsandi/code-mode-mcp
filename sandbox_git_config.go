package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"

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

func readBoundedGitConfigFileWithFingerprint(ctx context.Context, path, canonicalBoundary string, maxFileBytes int64, remainingTotal *int64, fp *gitValidationFingerprint) ([]byte, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	resolved, err := safepath.ResolveCanonicalPath(path)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve git config path %q: %w", path, err)
	}
	if canonicalBoundary != "" && !safepath.IsWithinRoot(canonicalBoundary, resolved) {
		return nil, fmt.Errorf("git config path %q escapes workspace root %q", path, canonicalBoundary)
	}
	if fp != nil {
		cleanPath := filepath.Clean(path)
		if cleanPath != resolved {
			fp.recordLstat(cleanPath)
		}
	}

	linfo, err := os.Lstat(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if fp != nil {
				fp.recordAbsent(resolved)
			}
			return nil, err
		}
		return nil, fmt.Errorf("failed to stat git config path %q: %w", path, err)
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("git config path %q is not a regular file", path)
	}
	if maxFileBytes > 0 && linfo.Size() > maxFileBytes {
		return nil, fmt.Errorf("git config file %q exceeds size limit (%d bytes)", path, maxFileBytes)
	}

	f, err := os.OpenFile(resolved, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if fp != nil {
				fp.recordAbsent(resolved)
			}
			return nil, err
		}
		return nil, fmt.Errorf("failed to open git config path %q: %w", path, err)
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("failed to stat open git config file %q: %w", path, err)
	}
	if !finfo.Mode().IsRegular() {
		return nil, fmt.Errorf("git config path %q is not a regular file", path)
	}

	limit := maxFileBytes
	if remainingTotal != nil {
		if *remainingTotal <= 0 {
			return nil, fmt.Errorf("git config total size exceeds limit (%d bytes) at %q", maxGitConfigTotalBytes, path)
		}
		if limit <= 0 || *remainingTotal < limit {
			limit = *remainingTotal
		}
	}

	var reader io.Reader = f
	if limit > 0 {
		reader = io.LimitReader(f, limit+1)
	}
	var buf bytes.Buffer
	chunk := make([]byte, 32*1024)
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		n, rerr := reader.Read(chunk)
		if n > 0 {
			buf.Write(chunk[:n])
			if limit > 0 && int64(buf.Len()) > limit {
				if remainingTotal != nil && int64(buf.Len()) > *remainingTotal {
					return nil, fmt.Errorf("git config total size exceeds limit (%d bytes) at %q", maxGitConfigTotalBytes, path)
				}
				return nil, fmt.Errorf("git config file %q exceeds size limit (%d bytes)", path, maxFileBytes)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, fmt.Errorf("failed to read git config path %q: %w", path, rerr)
		}
	}
	if remainingTotal != nil {
		*remainingTotal -= int64(buf.Len())
	}
	if fp != nil {
		fp.recordFile(resolved, linfo)
	}
	return buf.Bytes(), nil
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

type containedGitDirs struct {
	gitDir    string
	commonDir string
}

const (
	maxGitDirHops               = 16
	maxGitAlternatesDepth       = 8
	maxGitMetadataWalkDepth     = 16
	maxGitMetadataEntries       = 131072
	gitMetadataReadDirBatchSize = 256
)

var gitMetadataEntryNames = []string{
	"HEAD",
	"index",
	"packed-refs",
	"FETCH_HEAD",
	"ORIG_HEAD",
	"MERGE_HEAD",
	"CHERRY_PICK_HEAD",
	"REVERT_HEAD",
	"BISECT_HEAD",
	"shallow",
	"info",
	"logs",
	"refs",
	"reftable",
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isGitLooseObjectFanoutDir(name string) bool {
	return len(name) == 2 && isHexDigit(name[0]) && isHexDigit(name[1])
}

func walkDirEntriesUnsorted(ctx context.Context, dirPath, label string, visitedEntries *int, maxEntries int, fn func(fs.DirEntry) error) error {
	f, err := os.Open(dirPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("failed to read %s directory %q: %w", label, dirPath, err)
	}
	defer f.Close()

	seenInDir := 0
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		batchSize := gitMetadataReadDirBatchSize
		if visitedEntries != nil && maxEntries > 0 {
			remaining := maxEntries - *visitedEntries
			if remaining < 0 {
				return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
			}
			if batchSize > remaining+1 {
				batchSize = remaining + 1
			}
		} else if maxEntries > 0 {
			remaining := maxEntries - seenInDir
			if remaining < 0 {
				return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
			}
			if batchSize > remaining+1 {
				batchSize = remaining + 1
			}
		}
		entries, rerr := f.ReadDir(batchSize)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			if errors.Is(rerr, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("failed to read %s directory %q: %w", label, dirPath, rerr)
		}
		seenInDir += len(entries)
		if maxEntries > 0 && seenInDir > maxEntries {
			return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
		}
		if visitedEntries != nil && maxEntries > 0 && *visitedEntries+len(entries) > maxEntries {
			return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
		}
		for _, entry := range entries {
			if err := fn(entry); err != nil {
				return err
			}
		}
		if errors.Is(rerr, io.EOF) {
			return nil
		}
	}
}

func walkGitDirContainment(ctx context.Context, dirPath, boundary, label string, nextDepth, maxDepth int, visitedEntries *int, maxEntries int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	cleanDir := filepath.Clean(dirPath)
	if visitedDirs != nil {
		if visitedDirs[cleanDir] {
			return nil
		}
		visitedDirs[cleanDir] = true
	}
	if nextDepth > maxDepth {
		return fmt.Errorf("%s directory depth exceeds limit (%d) at %q", label, maxDepth, cleanDir)
	}
	if fp != nil {
		fp.recordLstat(cleanDir)
	}
	return walkDirEntriesUnsorted(ctx, cleanDir, label, visitedEntries, maxEntries, func(entry fs.DirEntry) error {
		typ := entry.Type()
		if typ.IsRegular() {
			if visitedEntries != nil {
				*visitedEntries++
				if maxEntries > 0 && *visitedEntries > maxEntries {
					return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, cleanDir)
				}
			}
			return nil
		}
		child := filepath.Join(cleanDir, entry.Name())
		childKnownType := fs.FileMode(0)
		if typ&fs.ModeDir != 0 || typ&fs.ModeSymlink != 0 {
			childKnownType = typ
		}
		return validateGitPathContainmentWithType(ctx, child, childKnownType, boundary, label, nextDepth, maxDepth, visitedEntries, maxEntries, visitedDirs, fp)
	})
}

func validateGitPathContainmentWithType(ctx context.Context, targetPath string, knownType fs.FileMode, boundary, label string, depth, maxDepth int, visitedEntries *int, maxEntries int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	if boundary == "" {
		return nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if visitedEntries != nil {
		*visitedEntries++
		if maxEntries > 0 && *visitedEntries > maxEntries {
			return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, targetPath)
		}
	}

	mode := knownType
	var linfo fs.FileInfo
	if mode == 0 {
		info, err := os.Lstat(targetPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("failed to stat %s %q: %w", label, targetPath, err)
		}
		linfo = info
		mode = info.Mode()
	}

	if mode&os.ModeSymlink != 0 {
		if fp != nil {
			if linfo != nil {
				fp.recordPathInfo(targetPath, linfo)
			} else {
				fp.recordLstat(targetPath)
			}
		}
		resolved, rerr := safepath.ResolveCanonicalPath(targetPath)
		if rerr != nil {
			return fmt.Errorf("failed to resolve %s %q: %w", label, targetPath, rerr)
		}
		if !safepath.IsWithinRoot(boundary, resolved) {
			return fmt.Errorf("%s %q escapes workspace root %q", label, resolved, boundary)
		}
		targetInfo, serr := os.Stat(resolved)
		if serr != nil {
			if errors.Is(serr, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("failed to stat %s target %q: %w", label, resolved, serr)
		}
		if targetInfo.IsDir() {
			return walkGitDirContainment(ctx, resolved, boundary, label, depth+1, maxDepth, visitedEntries, maxEntries, visitedDirs, fp)
		}
		return nil
	}

	if mode.IsDir() {
		if fp != nil && linfo != nil {
			fp.recordDir(targetPath, linfo)
		}
		return walkGitDirContainment(ctx, targetPath, boundary, label, depth+1, maxDepth, visitedEntries, maxEntries, visitedDirs, fp)
	}
	return nil
}

func validateGitMetadataContainment(ctx context.Context, dir, boundary string, visitedEntries *int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	if boundary == "" || dir == "" {
		return nil
	}
	for _, name := range gitMetadataEntryNames {
		entryPath := filepath.Join(dir, name)
		if err := validateGitPathContainmentWithType(ctx, entryPath, 0, boundary, "git metadata path", 0, maxGitMetadataWalkDepth, visitedEntries, maxGitMetadataEntries, visitedDirs, fp); err != nil {
			return err
		}
	}
	return nil
}

func validateGitObjectsDirEntries(ctx context.Context, objectsDir, boundary string, visitedEntries *int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	if boundary == "" || objectsDir == "" {
		return nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	info, err := os.Stat(objectsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if fp != nil {
				fp.recordAbsent(objectsDir)
			}
			return nil
		}
		return fmt.Errorf("failed to stat git objects directory %q: %w", objectsDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("git objects path %q is not a directory", objectsDir)
	}
	if fp != nil {
		fp.recordLstat(objectsDir)
	}
	return walkDirEntriesUnsorted(ctx, objectsDir, "git objects", visitedEntries, maxGitMetadataEntries, func(entry fs.DirEntry) error {
		name := entry.Name()
		if name != "pack" && name != "info" && !isGitLooseObjectFanoutDir(name) {
			return nil
		}
		childPath := filepath.Join(objectsDir, name)
		typ := entry.Type()
		childKnownType := fs.FileMode(0)
		if typ&fs.ModeDir != 0 || typ&fs.ModeSymlink != 0 {
			childKnownType = typ
		}
		return validateGitPathContainmentWithType(ctx, childPath, childKnownType, boundary, "git objects path", 0, maxGitMetadataWalkDepth, visitedEntries, maxGitMetadataEntries, visitedDirs, fp)
	})
}

func firstTrimmedLine(data []byte) string {
	s := string(data)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[:idx]
	}
	return strings.TrimSpace(strings.TrimSuffix(s, "\r"))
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

func resolveContainedGitDirPath(ctx context.Context, dotGit, boundary string, remainingTotal *int64, fp *gitValidationFingerprint) (string, error) {
	cur := dotGit
	for hops := 0; hops <= maxGitDirHops; hops++ {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return "", err
			}
		}
		if fp != nil {
			fp.recordLstat(cur)
		}
		resolved, err := safepath.ResolveCanonicalPath(cur)
		if err != nil {
			return "", fmt.Errorf("failed to resolve git directory %q: %w", cur, err)
		}
		if boundary != "" && !safepath.IsWithinRoot(boundary, resolved) {
			return "", fmt.Errorf("git directory %q escapes workspace root %q", resolved, boundary)
		}

		info, err := os.Lstat(resolved)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if fp != nil {
					fp.recordAbsent(resolved)
				}
				return "", nil
			}
			return "", fmt.Errorf("failed to stat git directory %q: %w", resolved, err)
		}
		if info.IsDir() {
			if fp != nil {
				fp.recordDir(resolved, info)
			}
			return resolved, nil
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("git config path %q is not a regular file", resolved)
		}

		data, err := readBoundedGitConfigFileWithFingerprint(ctx, resolved, boundary, maxGitConfigFileBytes, remainingTotal, fp)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", nil
			}
			return "", err
		}
		line := firstTrimmedLine(data)
		if !strings.HasPrefix(strings.ToLower(line), "gitdir:") {
			return "", nil
		}
		target := strings.TrimSpace(line[len("gitdir:"):])
		if target == "" {
			return "", nil
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(resolved), target)
		}
		cur = filepath.Clean(target)
	}
	return "", fmt.Errorf("gitdir indirection depth exceeds limit (%d) at %q", maxGitDirHops, dotGit)
}

func validateAlternatesContainment(ctx context.Context, objectsDir, boundary string, remainingTotal *int64, visited map[string]bool, visitedEntries *int, visitedDirs map[string]bool, depth int, fp *gitValidationFingerprint) error {
	if boundary == "" {
		return nil
	}
	cleanObjects := filepath.Clean(objectsDir)
	if visited[cleanObjects] {
		return nil
	}
	if depth > maxGitAlternatesDepth {
		return fmt.Errorf("git alternates depth exceeds limit (%d) at %q", maxGitAlternatesDepth, cleanObjects)
	}
	visited[cleanObjects] = true

	if err := validateGitObjectsDirEntries(ctx, cleanObjects, boundary, visitedEntries, visitedDirs, fp); err != nil {
		return err
	}

	altFile := filepath.Join(cleanObjects, "info", "alternates")
	data, err := readBoundedGitConfigFileWithFingerprint(ctx, altFile, boundary, maxGitConfigFileBytes, remainingTotal, fp)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	resolvedAltFile, err := safepath.ResolveCanonicalPath(altFile)
	if err != nil {
		return fmt.Errorf("failed to resolve git alternates file %q: %w", altFile, err)
	}
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		target := line
		if strings.HasPrefix(target, "\"") {
			unquoted, uerr := strconv.Unquote(target)
			if uerr != nil {
				return fmt.Errorf("invalid quoted path in git alternates file %q: %w", resolvedAltFile, uerr)
			}
			target = unquoted
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(cleanObjects, target)
		}
		resolvedTarget, rerr := safepath.ResolveCanonicalPath(target)
		if rerr != nil {
			return fmt.Errorf("failed to resolve git alternate object directory %q: %w", target, rerr)
		}
		if !safepath.IsWithinRoot(boundary, resolvedTarget) {
			return fmt.Errorf("git alternate object directory %q escapes workspace root %q", resolvedTarget, boundary)
		}
		if err := validateAlternatesContainment(ctx, resolvedTarget, boundary, remainingTotal, visited, visitedEntries, visitedDirs, depth+1, fp); err != nil {
			return err
		}
	}
	return nil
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

func validateGitCoreWorktree(rawVal, gitDir, boundaryRoot string, fp *gitValidationFingerprint) error {
	val := strings.TrimSpace(rawVal)
	if val == "" {
		return fmt.Errorf("git core.worktree must not be empty")
	}
	target, expanded, err := expandGitConfigTildePath(val, "git core.worktree")
	if err != nil {
		return err
	}
	if !expanded && !filepath.IsAbs(target) {
		if gitDir == "" {
			return fmt.Errorf("git core.worktree %q cannot be resolved without a git directory", rawVal)
		}
		target = filepath.Join(gitDir, target)
	}
	resolved, err := resolveCanonicalDir(target)
	if err != nil {
		return fmt.Errorf("git core.worktree %q cannot be resolved: %w", rawVal, err)
	}
	if boundaryRoot != "" && !safepath.IsWithinRoot(boundaryRoot, resolved) {
		return fmt.Errorf("git core.worktree %q escapes workspace root", rawVal)
	}
	if fp != nil {
		fp.recordLstat(target)
		if cleanTarget := filepath.Clean(target); cleanTarget != resolved {
			fp.recordLstat(resolved)
		}
	}
	return nil
}

func validateGitObjectsContainment(ctx context.Context, dir, boundary string, remainingTotal *int64, visited map[string]bool, visitedEntries *int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	if boundary == "" || dir == "" {
		return nil
	}
	objectsPath := filepath.Join(dir, "objects")
	linfo, err := os.Lstat(objectsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if fp != nil {
				fp.recordAbsent(objectsPath)
			}
			return nil
		}
		return fmt.Errorf("failed to stat git objects directory %q: %w", objectsPath, err)
	}
	if fp != nil {
		fp.recordPathInfo(objectsPath, linfo)
	}
	resolvedObjects, err := safepath.ResolveCanonicalPath(objectsPath)
	if err != nil {
		return fmt.Errorf("failed to resolve git objects directory %q: %w", objectsPath, err)
	}
	if !safepath.IsWithinRoot(boundary, resolvedObjects) {
		return fmt.Errorf("git objects directory %q escapes workspace root %q", resolvedObjects, boundary)
	}
	return validateAlternatesContainment(ctx, resolvedObjects, boundary, remainingTotal, visited, visitedEntries, visitedDirs, 0, fp)
}

func isValidGitHeadRef(data []byte) bool {
	s := string(data)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimSuffix(s, "\r")
	if after, ok := strings.CutPrefix(s, "ref:"); ok {
		ref := strings.TrimSpace(after)
		return ref != "" && !strings.ContainsAny(ref, "\x00 \t\r\n")
	}
	oid := strings.TrimRight(s, " \t")
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	for i := 0; i < len(oid); i++ {
		if !isHexDigit(oid[i]) {
			return false
		}
	}
	return true
}

func isValidGitDir(ctx context.Context, gitDir, commonDir, boundary string, remainingTotal *int64, fp *gitValidationFingerprint) (bool, error) {
	headPath := filepath.Join(gitDir, "HEAD")
	linfo, err := os.Lstat(headPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if fp != nil {
				fp.recordAbsent(headPath)
			}
			return false, nil
		}
		return false, fmt.Errorf("failed to stat git HEAD %q: %w", headPath, err)
	}
	if linfo.IsDir() {
		return false, nil
	}
	headBytes, err := readBoundedGitConfigFileWithFingerprint(ctx, headPath, boundary, maxGitConfigFileBytes, remainingTotal, fp)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if !isValidGitHeadRef(headBytes) {
		return false, nil
	}

	dirExists := func(p string) bool {
		info, serr := os.Stat(p)
		return serr == nil && info.IsDir()
	}
	hasObjects := dirExists(filepath.Join(gitDir, "objects")) ||
		(commonDir != "" && dirExists(filepath.Join(commonDir, "objects")))
	if !hasObjects {
		return false, nil
	}
	hasRefs := dirExists(filepath.Join(gitDir, "refs")) ||
		dirExists(filepath.Join(gitDir, "reftable")) ||
		(commonDir != "" && (dirExists(filepath.Join(commonDir, "refs")) || dirExists(filepath.Join(commonDir, "reftable"))))
	return hasRefs, nil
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

	var results []containedGitDirs
	seenGitDirs := make(map[string]bool)
	visitedAlternates := make(map[string]bool)
	visitedDirs := make(map[string]bool)
	visitedEntries := 0

	addAndValidateCandidate := func(candidateGitDir string) (bool, error) {
		cleanGitDir := filepath.Clean(candidateGitDir)
		if seenGitDirs[cleanGitDir] {
			return false, nil
		}
		seenGitDirs[cleanGitDir] = true
		if fp != nil {
			fp.recordLstat(cleanGitDir)
		}

		commonDir := ""
		commondirPath := filepath.Join(cleanGitDir, "commondir")
		commondirBytes, rerr := readBoundedGitConfigFileWithFingerprint(ctx, commondirPath, boundary, maxGitConfigFileBytes, remainingTotal, fp)
		if rerr != nil {
			if !errors.Is(rerr, os.ErrNotExist) {
				return false, rerr
			}
		} else {
			commonTarget := firstTrimmedLine(commondirBytes)
			if commonTarget != "" {
				if !filepath.IsAbs(commonTarget) {
					commonTarget = filepath.Join(cleanGitDir, commonTarget)
				}
				resolvedCommon, rerr := safepath.ResolveCanonicalPath(commonTarget)
				if rerr != nil {
					return false, fmt.Errorf("failed to resolve git commondir target %q: %w", commonTarget, rerr)
				}
				if boundary != "" && !safepath.IsWithinRoot(boundary, resolvedCommon) {
					return false, fmt.Errorf("git commondir %q escapes workspace root %q", resolvedCommon, boundary)
				}
				commonDir = resolvedCommon
				if fp != nil {
					fp.recordLstat(commonDir)
				}
			}
		}

		if err := validateGitMetadataContainment(ctx, cleanGitDir, boundary, &visitedEntries, visitedDirs, fp); err != nil {
			return false, err
		}
		if err := validateGitObjectsContainment(ctx, cleanGitDir, boundary, remainingTotal, visitedAlternates, &visitedEntries, visitedDirs, fp); err != nil {
			return false, err
		}
		if commonDir != "" && commonDir != cleanGitDir {
			if err := validateGitMetadataContainment(ctx, commonDir, boundary, &visitedEntries, visitedDirs, fp); err != nil {
				return false, err
			}
			if err := validateGitObjectsContainment(ctx, commonDir, boundary, remainingTotal, visitedAlternates, &visitedEntries, visitedDirs, fp); err != nil {
				return false, err
			}
		}

		results = append(results, containedGitDirs{
			gitDir:    cleanGitDir,
			commonDir: commonDir,
		})

		return isValidGitDir(ctx, cleanGitDir, commonDir, boundary, remainingTotal, fp)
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

		foundValid := false

		dotGit := filepath.Join(dir, ".git")
		if _, lerr := os.Lstat(dotGit); lerr == nil {
			resolved, rerr := resolveContainedGitDirPath(ctx, dotGit, boundary, remainingTotal, fp)
			if rerr != nil {
				return nil, rerr
			}
			if resolved != "" {
				valid, verr := addAndValidateCandidate(resolved)
				if verr != nil {
					return nil, verr
				}
				if valid {
					foundValid = true
				}
			}
		} else if errors.Is(lerr, os.ErrNotExist) {
			if fp != nil {
				fp.recordAbsent(dotGit)
			}
		} else {
			return nil, fmt.Errorf("failed to stat %q: %w", dotGit, lerr)
		}

		if isBareGitDir(dir) || isBareGitDirWithCommonDir(dir) {
			valid, verr := addAndValidateCandidate(dir)
			if verr != nil {
				return nil, verr
			}
			if valid {
				foundValid = true
			}
		} else if fp != nil {
			fp.recordLstat(filepath.Join(dir, "HEAD"))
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

	return results, nil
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

func parseGitConfigHeader(line string) (section, subsection, rest string, ok bool) {
	if !strings.HasPrefix(line, "[") {
		return "", "", "", false
	}
	inQuote := false
	escaped := false
	closeIdx := -1
	for i := 1; i < len(line); i++ {
		c := line[i]
		if inQuote {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inQuote = false
			}
			continue
		}
		if c == '"' {
			inQuote = true
			continue
		}
		if c == ']' {
			closeIdx = i
			break
		}
	}
	if closeIdx < 0 {
		return "", "", "", false
	}
	inner := strings.TrimSpace(line[1:closeIdx])
	rest = strings.TrimSpace(line[closeIdx+1:])
	if inner == "" || strings.ContainsAny(inner, "\x00\r\n") {
		return "", "", "", false
	}
	if before, after, ok := strings.Cut(inner, `"`); ok {
		section = strings.ToLower(strings.TrimSpace(before))
		subPart := after
		var sb strings.Builder
		esc := false
		for i := 0; i < len(subPart); i++ {
			c := subPart[i]
			if esc {
				sb.WriteByte(c)
				esc = false
				continue
			}
			if c == '\\' {
				esc = true
				continue
			}
			if c == '"' {
				break
			}
			sb.WriteByte(c)
		}
		subsection = sb.String()
		return section, subsection, rest, section != ""
	}
	if before, after, ok := strings.Cut(inner, "."); ok {
		section = strings.ToLower(strings.TrimSpace(before))
		subsection = strings.ToLower(strings.TrimSpace(after))
		return section, subsection, rest, section != ""
	}
	section = strings.ToLower(inner)
	return section, "", rest, section != ""
}

func isValidGitConfigKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		isAlpha := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit && c != '-' {
			return false
		}
	}
	return true
}

func parseGitConfigKeyValue(line string) (key, val string, ok bool) {
	line = strings.TrimSpace(line)
	if line == "" || line[0] == '#' || line[0] == ';' {
		return "", "", false
	}
	before, after, ok := strings.Cut(line, "=")
	if !ok {
		// Boolean shorthand key without '=' (implies true in Git config)
		rawKey := line
		if idx := strings.IndexAny(rawKey, "#;"); idx >= 0 {
			rawKey = rawKey[:idx]
		}
		key = strings.ToLower(strings.TrimSpace(rawKey))
		if !isValidGitConfigKey(key) {
			return "", "", false
		}
		return key, "true", true
	}
	key = strings.ToLower(strings.TrimSpace(before))
	if !isValidGitConfigKey(key) {
		return "", "", false
	}
	rawVal := strings.TrimLeft(after, " \t")
	var sb strings.Builder
	var pendingSpace strings.Builder
	inQuote := false
	escaped := false
	for i := 0; i < len(rawVal); i++ {
		c := rawVal[i]
		if escaped {
			if pendingSpace.Len() > 0 {
				sb.WriteString(pendingSpace.String())
				pendingSpace.Reset()
			}
			switch c {
			case 'n':
				sb.WriteByte('\n')
			case 't':
				sb.WriteByte('\t')
			case 'b':
				sb.WriteByte('\b')
			default:
				sb.WriteByte(c)
			}
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c == '"' {
			if !inQuote && pendingSpace.Len() > 0 {
				sb.WriteString(pendingSpace.String())
				pendingSpace.Reset()
			}
			inQuote = !inQuote
			continue
		}
		if !inQuote {
			if c == '#' || c == ';' {
				break
			}
			if c == ' ' || c == '\t' {
				pendingSpace.WriteByte(c)
				continue
			}
		}
		if pendingSpace.Len() > 0 {
			sb.WriteString(pendingSpace.String())
			pendingSpace.Reset()
		}
		sb.WriteByte(c)
	}
	if inQuote || escaped {
		return "", "", false
	}
	return key, sb.String(), true
}

func joinGitConfigContinuationLines(content string) []string {
	rawLines := strings.Split(content, "\n")
	out := make([]string, 0, len(rawLines))
	var acc strings.Builder
	continuing := false
	inQuote := false
	for _, raw := range rawLines {
		line := strings.TrimSuffix(raw, "\r")
		escaped := false
		commented := false
		for i := 0; i < len(line); i++ {
			c := line[i]
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inQuote = !inQuote
				continue
			}
			if !inQuote && (c == '#' || c == ';') {
				commented = true
				break
			}
		}
		if !commented && escaped {
			acc.WriteString(line[:len(line)-1])
			continuing = true
			continue
		}
		if continuing {
			acc.WriteString(line)
			out = append(out, acc.String())
			acc.Reset()
			continuing = false
		} else {
			out = append(out, line)
		}
		inQuote = false
	}
	if continuing {
		out = append(out, acc.String())
	}
	return out
}

// maxGitConfigIncludeDepth is strictly greater than Git's MAX_INCLUDE_DEPTH (10)
// so that all include chains Git can follow are scanned, while deeper chains fail closed.
const maxGitConfigIncludeDepth = 16

func collectDangerousGitConfigOverrides(ctx context.Context, startDir, boundaryRoot string) ([]gitConfigOverride, error) {
	overrides, _, err := collectDangerousGitConfigOverridesWithFingerprint(ctx, startDir, boundaryRoot, 0)
	return overrides, err
}

func collectDangerousGitConfigOverridesWithFingerprint(ctx context.Context, startDir, boundaryRoot string, maxFingerprintPaths int) ([]gitConfigOverride, *gitValidationFingerprint, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}
	canonicalBoundary, err := canonicalizeGitBoundary(boundaryRoot)
	if err != nil {
		return nil, nil, err
	}
	var fp *gitValidationFingerprint
	if maxFingerprintPaths > 0 {
		fp = newGitValidationFingerprint(maxFingerprintPaths)
	}
	remainingTotal := int64(maxGitConfigTotalBytes)
	dirs, err := resolveContainedGitDirsWithFingerprint(ctx, startDir, canonicalBoundary, &remainingTotal, fp)
	if err != nil {
		return nil, nil, err
	}
	if len(dirs) == 0 {
		if fp != nil {
			fp.finalize()
		}
		return nil, fp, nil
	}
	overrides, err := scanDangerousGitConfigSourcesWithFingerprint(ctx, gitDirsConfigSourcesWithFingerprint(dirs, fp), canonicalBoundary, &remainingTotal, fp)
	if err != nil {
		return nil, nil, err
	}
	if fp != nil {
		fp.finalize()
	}
	return overrides, fp, nil
}

type gitConfigScanner struct {
	ctx               context.Context
	canonicalBoundary string
	remainingTotal    *int64
	fp                *gitValidationFingerprint
	visited           map[string]bool
	seenOverride      map[string]bool
	overrides         []gitConfigOverride
}

func (sc *gitConfigScanner) addOverride(key, val string) error {
	if strings.ContainsAny(key, "\x00\n\r") || strings.ContainsAny(val, "\x00\n\r") {
		return fmt.Errorf("git config override contains invalid control byte in key %q", key)
	}
	dedupKey := key + "\x00" + val
	if !sc.seenOverride[dedupKey] {
		sc.seenOverride[dedupKey] = true
		sc.overrides = append(sc.overrides, gitConfigOverride{key: key, value: val})
	}
	return nil
}

func resolveGitConfigIncludePath(section, val, absCfg string) (string, error) {
	incPath, expanded, err := expandGitConfigTildePath(val, "git config "+section+".path")
	if err != nil {
		return "", err
	}
	if !expanded && !filepath.IsAbs(incPath) {
		incPath = filepath.Join(filepath.Dir(absCfg), incPath)
	}
	return incPath, nil
}

func (sc *gitConfigScanner) handleKeyValue(section, subsection, key, val, absCfg, cfgGitDir string, depth int) error {
	switch section {
	case "core":
		if subsection == "" && key == "worktree" {
			return validateGitCoreWorktree(val, cfgGitDir, sc.canonicalBoundary, sc.fp)
		}
	case "filter":
		if subsection != "" && (key == "clean" || key == "smudge" || key == "process") {
			if err := sc.addOverride("filter."+subsection+"."+key, ""); err != nil {
				return err
			}
			if err := sc.addOverride("filter."+subsection+".required", "false"); err != nil {
				return err
			}
		}
	case "diff":
		if subsection != "" && (key == "command" || key == "textconv") {
			if err := sc.addOverride("diff."+subsection+"."+key, ""); err != nil {
				return err
			}
		}
	case "gpg":
		if subsection != "" && key == "program" {
			if err := sc.addOverride("gpg."+subsection+".program", "false"); err != nil {
				return err
			}
		}
	case "remote":
		if subsection != "" {
			switch key {
			case "uploadpack", "receivepack":
				if err := sc.addOverride("remote."+subsection+"."+key, "false"); err != nil {
					return err
				}
			case "proxy":
				if err := sc.addOverride("remote."+subsection+".proxy", ""); err != nil {
					return err
				}
			case "promisor":
				if err := sc.addOverride("remote."+subsection+".promisor", "false"); err != nil {
					return err
				}
			}
		}
	case "include", "includeif":
		if key == "path" && val != "" {
			incPath, err := resolveGitConfigIncludePath(section, val, absCfg)
			if err != nil {
				return err
			}
			return sc.scanFile(incPath, cfgGitDir, depth+1)
		}
	}
	return nil
}

func (sc *gitConfigScanner) scanFile(cfgPath, cfgGitDir string, depth int) error {
	if sc.ctx != nil {
		if err := sc.ctx.Err(); err != nil {
			return err
		}
	}
	absCfg := filepath.Clean(cfgPath)
	visitKey := absCfg + "\x00" + cfgGitDir
	if sc.visited[visitKey] {
		return nil
	}
	if depth > maxGitConfigIncludeDepth {
		return fmt.Errorf("git config include depth exceeds limit (%d) at %s", maxGitConfigIncludeDepth, absCfg)
	}
	sc.visited[visitKey] = true

	data, err := readBoundedGitConfigFileWithFingerprint(sc.ctx, absCfg, sc.canonicalBoundary, maxGitConfigFileBytes, sc.remainingTotal, sc.fp)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return fmt.Errorf("git config contains NUL byte in %s", absCfg)
	}

	section := ""
	subsection := ""
	content := strings.TrimPrefix(string(data), "\xef\xbb\xbf")
	for _, rawLine := range joinGitConfigContinuationLines(content) {
		rest := strings.TrimSpace(rawLine)
		if rest == "" || rest[0] == '#' || rest[0] == ';' {
			continue
		}
		for rest != "" && rest[0] == '[' {
			sec, sub, nextRest, ok := parseGitConfigHeader(rest)
			if !ok {
				return fmt.Errorf("malformed git config header in %s", absCfg)
			}
			section = sec
			subsection = sub
			rest = strings.TrimSpace(nextRest)
			if rest == "" || rest[0] == '#' || rest[0] == ';' {
				rest = ""
				break
			}
		}
		if rest == "" {
			continue
		}
		k, v, ok := parseGitConfigKeyValue(rest)
		if !ok {
			return fmt.Errorf("malformed git config entry in %s", absCfg)
		}
		if err := sc.handleKeyValue(section, subsection, k, v, absCfg, cfgGitDir, depth); err != nil {
			return err
		}
	}
	return nil
}

func scanDangerousGitConfigSourcesWithFingerprint(ctx context.Context, cfgSources []gitConfigSource, canonicalBoundary string, remainingTotal *int64, fp *gitValidationFingerprint) ([]gitConfigOverride, error) {
	if len(cfgSources) == 0 {
		return nil, nil
	}

	sc := &gitConfigScanner{
		ctx:               ctx,
		canonicalBoundary: canonicalBoundary,
		remainingTotal:    remainingTotal,
		fp:                fp,
		visited:           make(map[string]bool),
		seenOverride:      make(map[string]bool),
	}
	for _, src := range cfgSources {
		if err := sc.scanFile(src.path, src.gitDir, 0); err != nil {
			return nil, err
		}
	}
	return sc.overrides, nil
}

var (
	collectGitConfigOverridesFn       = collectDangerousGitConfigOverrides
	defaultCollectGitConfigOverridesP = reflect.ValueOf(collectDangerousGitConfigOverrides).Pointer()
)

func isDefaultCollectGitConfigOverridesFn() bool {
	if collectGitConfigOverridesFn == nil {
		return false
	}
	return reflect.ValueOf(collectGitConfigOverridesFn).Pointer() == defaultCollectGitConfigOverridesP
}
