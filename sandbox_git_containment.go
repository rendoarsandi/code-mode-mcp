package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"

	"code-mode-mcp/internal/safepath"
)

const (
	maxGitDirHops               = 16
	maxGitAlternatesDepth       = 8
	maxGitMetadataWalkDepth     = 16
	maxGitMetadataEntries       = 131072
	gitMetadataReadDirBatchSize = 256
)

type gitEntryCounter struct {
	seq    *int
	shared *atomic.Int64
}

func (c gitEntryCounter) active() bool {
	return c.shared != nil || c.seq != nil
}

func (c gitEntryCounter) load() int {
	if c.shared != nil {
		return int(c.shared.Load())
	}
	if c.seq != nil {
		return *c.seq
	}
	return 0
}

func (c gitEntryCounter) add(delta int) int {
	if c.shared != nil {
		return int(c.shared.Add(int64(delta)))
	}
	if c.seq != nil {
		*c.seq += delta
		return *c.seq
	}
	return 0
}

var gitMetadataEntryNames = []string{
	"HEAD", "index", "packed-refs", "FETCH_HEAD", "ORIG_HEAD",
	"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_HEAD",
	"shallow", "info", "logs", "refs", "reftable",
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isGitLooseObjectFanoutDir(name string) bool {
	return len(name) == 2 && isHexDigit(name[0]) && isHexDigit(name[1])
}

func walkDirEntriesUnsorted(ctx context.Context, dirPath, label string, visitedEntries *int, maxEntries int, fn func(fs.DirEntry) error) error {
	return walkDirEntriesUnsortedWithCounter(ctx, dirPath, label, gitEntryCounter{seq: visitedEntries}, maxEntries, fn)
}

func walkDirEntriesUnsortedWithCounter(ctx context.Context, dirPath, label string, counter gitEntryCounter, maxEntries int, fn func(fs.DirEntry) error) error {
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
		if counter.active() && maxEntries > 0 {
			remaining := maxEntries - counter.load()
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
		if counter.active() && maxEntries > 0 && counter.load()+len(entries) > maxEntries {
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
	return walkGitDirContainmentWithState(ctx, dirPath, boundary, label, nextDepth, maxDepth, gitEntryCounter{seq: visitedEntries}, maxEntries, nil, visitedDirs, fp)
}

func walkGitDirContainmentWithState(ctx context.Context, dirPath, boundary, label string, nextDepth, maxDepth int, counter gitEntryCounter, maxEntries int, baseVisitedDirs, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	cleanDir := filepath.Clean(dirPath)
	if baseVisitedDirs != nil && baseVisitedDirs[cleanDir] {
		return nil
	}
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
	return scanGitContainmentDirEntriesWithCounter(ctx, cleanDir, label, counter, maxEntries, func(name string, knownType fs.FileMode) error {
		child := filepath.Join(cleanDir, name)
		return validateGitPathContainmentWithState(ctx, child, knownType, boundary, label, nextDepth, maxDepth, counter, maxEntries, baseVisitedDirs, visitedDirs, fp)
	})
}

func validateGitPathContainmentWithType(ctx context.Context, targetPath string, knownType fs.FileMode, boundary, label string, depth, maxDepth int, visitedEntries *int, maxEntries int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	return validateGitPathContainmentWithState(ctx, targetPath, knownType, boundary, label, depth, maxDepth, gitEntryCounter{seq: visitedEntries}, maxEntries, nil, visitedDirs, fp)
}

func validateGitPathContainmentWithState(ctx context.Context, targetPath string, knownType fs.FileMode, boundary, label string, depth, maxDepth int, counter gitEntryCounter, maxEntries int, baseVisitedDirs, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	if boundary == "" {
		return nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if counter.active() {
		total := counter.add(1)
		if maxEntries > 0 && total > maxEntries {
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
			return walkGitDirContainmentWithState(ctx, resolved, boundary, label, depth+1, maxDepth, counter, maxEntries, baseVisitedDirs, visitedDirs, fp)
		}
		return nil
	}

	if mode.IsDir() {
		if fp != nil && linfo != nil {
			fp.recordDir(targetPath, linfo)
		}
		return walkGitDirContainmentWithState(ctx, targetPath, boundary, label, depth+1, maxDepth, counter, maxEntries, baseVisitedDirs, visitedDirs, fp)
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
	return validateGitObjectsDirEntriesWithLimit(ctx, objectsDir, boundary, visitedEntries, maxGitMetadataEntries, visitedDirs, fp)
}

func validateGitObjectsDirEntriesPortable(ctx context.Context, objectsDir, boundary string, visitedEntries *int, maxEntries int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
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
	return walkDirEntriesUnsorted(ctx, objectsDir, "git objects", visitedEntries, maxEntries, func(entry fs.DirEntry) error {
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
		return validateGitPathContainmentWithType(ctx, childPath, childKnownType, boundary, "git objects path", 0, maxGitMetadataWalkDepth, visitedEntries, maxEntries, visitedDirs, fp)
	})
}

func firstLineTrimCRLF(data []byte) string {
	s := string(data)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = s[:idx]
	}
	return strings.TrimRight(s, "\r\n")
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
			hint := ""
			slash := filepath.ToSlash(resolved)
			if strings.Contains(slash, ".git/worktrees/") || filepath.Base(filepath.Dir(resolved)) == "worktrees" {
				hint = " (linked/detached git worktree stores metadata outside the worktree; use run_command for git status/diff)"
			}
			return "", fmt.Errorf("git directory %q escapes workspace root %q%s", resolved, boundary, hint)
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
		line := firstLineTrimCRLF(data)
		target, ok := strings.CutPrefix(line, "gitdir: ")
		if !ok || target == "" {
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
		if fp != nil {
			fp.recordResolvedPath(target, resolvedTarget)
		}
		if err := validateAlternatesContainment(ctx, resolvedTarget, boundary, remainingTotal, visited, visitedEntries, visitedDirs, depth+1, fp); err != nil {
			return err
		}
	}
	return nil
}

func validateGitCoreWorktree(rawVal, gitDir, boundaryRoot string, fp *gitValidationFingerprint) error {
	if rawVal == "" {
		return fmt.Errorf("git core.worktree must not be empty")
	}
	target, expanded, err := expandGitConfigTildePath(rawVal, "git core.worktree")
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
	for i := range len(oid) {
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
