package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"code-mode-mcp/internal/safepath"
)

type gitContainmentDirOpenKind uint8

const (
	gitContainmentDirOpenSymlink gitContainmentDirOpenKind = iota + 1
	gitContainmentDirOpenNotDir
)

type gitContainmentDirOpenError struct {
	kind gitContainmentDirOpenKind
	path string
	err  error
}

func (e *gitContainmentDirOpenError) Error() string {
	reason := "open failed"
	switch e.kind {
	case gitContainmentDirOpenSymlink:
		reason = "refusing to follow symlink"
	case gitContainmentDirOpenNotDir:
		reason = "not a directory"
	}
	if e.err != nil {
		return fmt.Sprintf("open dir %s: %s: %v", e.path, reason, e.err)
	}
	return fmt.Sprintf("open dir %s: %s", e.path, reason)
}

func (e *gitContainmentDirOpenError) Unwrap() error {
	return e.err
}

func isGitContainmentDirSymlinkError(err error) bool {
	var oe *gitContainmentDirOpenError
	return errors.As(err, &oe) && oe.kind == gitContainmentDirOpenSymlink
}

func isGitContainmentDirNotDirError(err error) bool {
	var oe *gitContainmentDirOpenError
	return errors.As(err, &oe) && oe.kind == gitContainmentDirOpenNotDir
}

func openGitContainmentDirNoFollowLstat(dirPath string) (*os.File, error) {
	info, err := os.Lstat(dirPath)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, &gitContainmentDirOpenError{
			kind: gitContainmentDirOpenSymlink,
			path: dirPath,
		}
	}
	if !info.IsDir() {
		return nil, &gitContainmentDirOpenError{
			kind: gitContainmentDirOpenNotDir,
			path: dirPath,
		}
	}
	f, err := os.Open(dirPath)
	if err != nil {
		return nil, err
	}
	statInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !statInfo.IsDir() {
		_ = f.Close()
		return nil, &gitContainmentDirOpenError{
			kind: gitContainmentDirOpenNotDir,
			path: dirPath,
		}
	}
	return f, nil
}

func walkOpenDirEntriesUnsorted(ctx context.Context, f *os.File, dirPath, label string, state *gitContainmentWalkState, maxEntries int, fn func(fs.DirEntry) error) error {
	seenInDir := 0
	tracking := state.trackingEntries()
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		batchSize := gitMetadataReadDirBatchSize
		if tracking && maxEntries > 0 {
			remaining := maxEntries - state.currentEntries()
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

func scanGitContainmentDirEntriesStateWithOpen(
	ctx context.Context,
	dirPath, label string,
	state *gitContainmentWalkState,
	fp *gitValidationFingerprint,
	openDir func(string) (*os.File, error),
	fn func(name string, knownType fs.FileMode) error,
) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	f, err := openDir(dirPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if fp != nil {
				fp.recordAbsent(dirPath)
			}
			return nil
		}
		if (isGitContainmentDirSymlinkError(err) || isGitContainmentDirNotDirError(err)) && fp != nil {
			fp.markUncacheable()
		}
		return fmt.Errorf("failed to read %s directory %q: %w", label, dirPath, err)
	}
	defer f.Close()

	if fp != nil && !fp.overflow && !fp.hasSeen(dirPath) {
		if info, serr := f.Stat(); serr == nil {
			fp.recordDir(dirPath, info)
		}
	}

	maxEntries := 0
	if state != nil {
		maxEntries = state.maxEntries
	}
	return walkOpenDirEntriesUnsorted(ctx, f, dirPath, label, state, maxEntries, func(entry fs.DirEntry) error {
		typ := entry.Type()
		if typ.IsRegular() {
			return state.addEntries(1, label, dirPath)
		}
		knownType := fs.FileMode(0)
		if typ&fs.ModeDir != 0 || typ&fs.ModeSymlink != 0 {
			knownType = typ
		}
		return fn(entry.Name(), knownType)
	})
}

func validateGitObjectsDirEntriesWithLimitAndOpen(
	ctx context.Context,
	objectsDir, boundary string,
	visitedEntries *int,
	maxEntries int,
	visitedDirs map[string]bool,
	fp *gitValidationFingerprint,
	openDir func(string) (*os.File, error),
) error {
	if boundary == "" || objectsDir == "" {
		return nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	cleanObjects := filepath.Clean(objectsDir)
	f, err := openDir(cleanObjects)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if fp != nil {
				fp.recordAbsent(cleanObjects)
			}
			return nil
		}
		if isGitContainmentDirNotDirError(err) {
			return fmt.Errorf("git objects path %q is not a directory", objectsDir)
		}
		if isGitContainmentDirSymlinkError(err) {
			resolved, rerr := safepath.ResolveCanonicalPath(cleanObjects)
			if rerr != nil {
				return fmt.Errorf("failed to resolve git objects directory %q: %w", objectsDir, rerr)
			}
			if !safepath.IsWithinRoot(boundary, resolved) {
				return fmt.Errorf("git objects directory %q escapes workspace root %q", resolved, boundary)
			}
			if fp != nil {
				fp.recordResolvedPath(cleanObjects, resolved)
			}
			cleanObjects = filepath.Clean(resolved)
			f, err = openDir(cleanObjects)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					if fp != nil {
						fp.recordAbsent(cleanObjects)
					}
					return nil
				}
				if isGitContainmentDirNotDirError(err) {
					return fmt.Errorf("git objects path %q is not a directory", objectsDir)
				}
				return fmt.Errorf("failed to stat git objects directory %q: %w", objectsDir, err)
			}
		} else {
			return fmt.Errorf("failed to stat git objects directory %q: %w", objectsDir, err)
		}
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		if errors.Is(err, os.ErrNotExist) {
			if fp != nil {
				fp.recordAbsent(cleanObjects)
			}
			return nil
		}
		return fmt.Errorf("failed to stat git objects directory %q: %w", objectsDir, err)
	}
	if !info.IsDir() {
		_ = f.Close()
		return fmt.Errorf("git objects path %q is not a directory", objectsDir)
	}
	if fp != nil && !fp.overflow && !fp.hasSeen(cleanObjects) {
		fp.recordDir(cleanObjects, info)
	}

	tasks := make([]gitObjectsChildTask, 0, 64)
	enumErr := walkOpenDirEntriesUnsorted(ctx, f, cleanObjects, "git objects", nil, maxEntries, func(entry fs.DirEntry) error {
		name := entry.Name()
		if name != "pack" && name != "info" && !isGitLooseObjectFanoutDir(name) {
			return nil
		}
		typ := entry.Type()
		knownType := fs.FileMode(0)
		if typ&fs.ModeDir != 0 || typ&fs.ModeSymlink != 0 {
			knownType = typ
		}
		tasks = append(tasks, gitObjectsChildTask{
			name:      name,
			knownType: knownType,
		})
		return nil
	})
	_ = f.Close()
	if enumErr != nil {
		return enumErr
	}

	return runGitObjectsFanoutTasks(ctx, tasks, visitedEntries, maxEntries, visitedDirs, fp, func(taskCtx context.Context, task gitObjectsChildTask, state *gitContainmentWalkState, workerFP *gitValidationFingerprint) error {
		childPath := filepath.Join(cleanObjects, task.name)
		return validateGitPathContainmentState(taskCtx, childPath, task.knownType, boundary, "git objects path", 0, maxGitMetadataWalkDepth, state, workerFP)
	})
}
