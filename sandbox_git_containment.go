package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"code-mode-mcp/internal/safepath"
)

const (
	maxGitDirHops               = 16
	maxGitAlternatesDepth       = 8
	maxGitMetadataWalkDepth     = 16
	maxGitMetadataEntries       = 131072
	gitMetadataReadDirBatchSize = 256
	gitObjectsFanoutSeqCutoff   = 4
)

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

type gitObjectsChildTask struct {
	name      string
	knownType fs.FileMode
}

func gitObjectsFanoutWorkers(taskCount int) int {
	if taskCount <= gitObjectsFanoutSeqCutoff {
		return 1
	}
	workers := runtime.GOMAXPROCS(0)
	if workers > maxWaveWorkers {
		workers = maxWaveWorkers
	}
	if workers > taskCount {
		workers = taskCount
	}
	if workers < 1 {
		return 1
	}
	return workers
}

type gitContainmentWalkState struct {
	visitedEntries *int
	atomicEntries  *atomic.Int64
	maxEntries     int
	visitedDirsMu  *sync.Mutex
	visitedDirs    map[string]bool
}

func (s *gitContainmentWalkState) trackingEntries() bool {
	return s != nil && (s.atomicEntries != nil || s.visitedEntries != nil)
}

func (s *gitContainmentWalkState) currentEntries() int {
	if s == nil {
		return 0
	}
	if s.atomicEntries != nil {
		return int(s.atomicEntries.Load())
	}
	if s.visitedEntries != nil {
		return *s.visitedEntries
	}
	return 0
}

func (s *gitContainmentWalkState) addEntries(n int, label, targetPath string) error {
	if s == nil || n == 0 {
		return nil
	}
	var total int
	if s.atomicEntries != nil {
		total = int(s.atomicEntries.Add(int64(n)))
	} else if s.visitedEntries != nil {
		*s.visitedEntries += n
		total = *s.visitedEntries
	} else {
		return nil
	}
	if s.maxEntries > 0 && total > s.maxEntries {
		return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, s.maxEntries, targetPath)
	}
	return nil
}

func (s *gitContainmentWalkState) markDirVisited(cleanDir string) bool {
	if s == nil || s.visitedDirs == nil {
		return false
	}
	if s.visitedDirsMu != nil {
		s.visitedDirsMu.Lock()
		defer s.visitedDirsMu.Unlock()
	}
	if s.visitedDirs[cleanDir] {
		return true
	}
	s.visitedDirs[cleanDir] = true
	return false
}

func runGitObjectsFanoutTasks(
	ctx context.Context,
	tasks []gitObjectsChildTask,
	visitedEntries *int,
	maxEntries int,
	visitedDirs map[string]bool,
	fp *gitValidationFingerprint,
	runTask func(ctx context.Context, task gitObjectsChildTask, state *gitContainmentWalkState, fp *gitValidationFingerprint) error,
) error {
	if len(tasks) == 0 {
		return nil
	}
	workers := gitObjectsFanoutWorkers(len(tasks))
	if workers <= 1 {
		state := gitContainmentWalkState{
			visitedEntries: visitedEntries,
			maxEntries:     maxEntries,
			visitedDirs:    visitedDirs,
		}
		for _, task := range tasks {
			if err := runTask(ctx, task, &state, fp); err != nil {
				return err
			}
		}
		return nil
	}

	parentCtx := ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	walkCtx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	var atomicVisited atomic.Int64
	var state gitContainmentWalkState
	state.maxEntries = maxEntries
	state.visitedDirs = visitedDirs
	if visitedEntries != nil {
		atomicVisited.Store(int64(*visitedEntries))
		state.atomicEntries = &atomicVisited
		defer func() {
			*visitedEntries = int(atomicVisited.Load())
		}()
	}
	var visitedDirsMu sync.Mutex
	if visitedDirs != nil {
		state.visitedDirsMu = &visitedDirsMu
	}

	var workerFPs []*gitValidationFingerprint
	if fp != nil && !fp.overflow {
		remaining := fp.maxPaths - len(fp.entries)
		if remaining < 1 {
			remaining = 1
		}
		workerFPs = make([]*gitValidationFingerprint, workers)
		for i := range workers {
			workerFPs[i] = newGitValidationFingerprint(remaining)
		}
	}

	var nextIdx atomic.Int64
	var firstErr error
	var errOnce sync.Once
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		var wfp *gitValidationFingerprint
		if workerFPs != nil {
			wfp = workerFPs[w]
		}
		go func(workerFP *gitValidationFingerprint) {
			defer wg.Done()
			for {
				if err := walkCtx.Err(); err != nil {
					recordErr(err)
					return
				}
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(tasks) {
					return
				}
				if err := runTask(walkCtx, tasks[idx], &state, workerFP); err != nil {
					recordErr(err)
					return
				}
			}
		}(wfp)
	}
	wg.Wait()

	if firstErr != nil {
		return firstErr
	}
	if fp != nil && !fp.overflow {
		for _, wfp := range workerFPs {
			fp.merge(wfp)
			if fp.overflow {
				break
			}
		}
	}
	return nil
}

func walkGitDirContainment(ctx context.Context, dirPath, boundary, label string, nextDepth, maxDepth int, visitedEntries *int, maxEntries int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	state := gitContainmentWalkState{
		visitedEntries: visitedEntries,
		maxEntries:     maxEntries,
		visitedDirs:    visitedDirs,
	}
	return walkGitDirContainmentState(ctx, dirPath, boundary, label, nextDepth, maxDepth, &state, fp)
}

func walkGitDirContainmentState(ctx context.Context, dirPath, boundary, label string, nextDepth, maxDepth int, state *gitContainmentWalkState, fp *gitValidationFingerprint) error {
	cleanDir := filepath.Clean(dirPath)
	if state.markDirVisited(cleanDir) {
		return nil
	}
	if nextDepth > maxDepth {
		return fmt.Errorf("%s directory depth exceeds limit (%d) at %q", label, maxDepth, cleanDir)
	}
	return scanGitContainmentDirEntriesState(ctx, cleanDir, label, state, fp, func(name string, knownType fs.FileMode) error {
		child := filepath.Join(cleanDir, name)
		return validateGitPathContainmentState(ctx, child, knownType, boundary, label, nextDepth, maxDepth, state, fp)
	})
}

func validateGitPathContainmentWithType(ctx context.Context, targetPath string, knownType fs.FileMode, boundary, label string, depth, maxDepth int, visitedEntries *int, maxEntries int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	state := gitContainmentWalkState{
		visitedEntries: visitedEntries,
		maxEntries:     maxEntries,
		visitedDirs:    visitedDirs,
	}
	return validateGitPathContainmentState(ctx, targetPath, knownType, boundary, label, depth, maxDepth, &state, fp)
}

func validateGitPathContainmentState(ctx context.Context, targetPath string, knownType fs.FileMode, boundary, label string, depth, maxDepth int, state *gitContainmentWalkState, fp *gitValidationFingerprint) error {
	if boundary == "" {
		return nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if err := state.addEntries(1, label, targetPath); err != nil {
		return err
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
		resolved, rerr := safepath.ResolveCanonicalPath(targetPath)
		if rerr != nil {
			return fmt.Errorf("failed to resolve %s %q: %w", label, targetPath, rerr)
		}
		if !safepath.IsWithinRoot(boundary, resolved) {
			return fmt.Errorf("%s %q escapes workspace root %q", label, resolved, boundary)
		}
		if fp != nil {
			fp.recordResolvedPath(targetPath, resolved)
		}
		targetInfo, serr := os.Stat(resolved)
		if serr != nil {
			if errors.Is(serr, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("failed to stat %s target %q: %w", label, resolved, serr)
		}
		if targetInfo.IsDir() {
			return walkGitDirContainmentState(ctx, resolved, boundary, label, depth+1, maxDepth, state, fp)
		}
		return nil
	}

	if mode.IsDir() {
		if fp != nil && linfo != nil {
			fp.recordDir(targetPath, linfo)
		}
		return walkGitDirContainmentState(ctx, targetPath, boundary, label, depth+1, maxDepth, state, fp)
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
		if fp != nil {
			fp.recordResolvedPath(cur, resolved)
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
			parentDir, perr := safepath.ResolveCanonicalPath(filepath.Dir(cur))
			if perr != nil {
				return "", fmt.Errorf("failed to resolve git directory parent %q: %w", filepath.Dir(cur), perr)
			}
			if boundary != "" && !safepath.IsWithinRoot(boundary, parentDir) {
				return "", fmt.Errorf("git directory %q escapes workspace root %q", parentDir, boundary)
			}
			target = filepath.Join(parentDir, target)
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
		fp.recordResolvedPath(target, resolved)
	}
	return nil
}

func validateGitObjectsContainment(ctx context.Context, dir, boundary string, remainingTotal *int64, visited map[string]bool, visitedEntries *int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	if boundary == "" || dir == "" {
		return nil
	}
	objectsPath := filepath.Join(dir, "objects")
	info, err := os.Lstat(objectsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if fp != nil {
				fp.recordAbsent(objectsPath)
			}
			return nil
		}
		return fmt.Errorf("failed to stat git objects directory %q: %w", objectsPath, err)
	}
	if info.Mode()&os.ModeSymlink == 0 && !info.IsDir() {
		return fmt.Errorf("git objects path %q is not a directory", objectsPath)
	}
	resolvedObjects, err := safepath.ResolveCanonicalPath(objectsPath)
	if err != nil {
		return fmt.Errorf("failed to resolve git objects directory %q: %w", objectsPath, err)
	}
	if !safepath.IsWithinRoot(boundary, resolvedObjects) {
		return fmt.Errorf("git objects directory %q escapes workspace root %q", resolvedObjects, boundary)
	}
	if fp != nil {
		fp.recordResolvedPath(objectsPath, resolvedObjects)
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
