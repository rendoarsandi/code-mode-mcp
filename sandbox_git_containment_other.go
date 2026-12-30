//go:build !linux

package main

import (
	"context"
	"io/fs"

	"code-mode-mcp/internal/safepath"
)

func scanGitContainmentDirEntries(ctx context.Context, dirPath, label string, visitedEntries *int, maxEntries int, fn func(name string, knownType fs.FileMode) error) error {
	state := gitContainmentWalkState{
		visitedEntries: visitedEntries,
		maxEntries:     maxEntries,
	}
	return scanGitContainmentDirEntriesState(ctx, dirPath, label, &state, nil, fn)
}

func scanGitContainmentDirEntriesState(ctx context.Context, dirPath, label string, state *gitContainmentWalkState, fp *gitValidationFingerprint, fn func(name string, knownType fs.FileMode) error) error {
	return scanGitContainmentDirEntriesStateWithOpen(ctx, dirPath, label, state, fp, safepath.OpenDirNoFollow, fn)
}

func validateGitObjectsDirEntriesWithLimit(ctx context.Context, objectsDir, boundary string, visitedEntries *int, maxEntries int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	return validateGitObjectsDirEntriesWithLimitAndOpen(ctx, objectsDir, boundary, visitedEntries, maxEntries, visitedDirs, fp, safepath.OpenDirNoFollow)
}
