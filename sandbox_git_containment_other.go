//go:build !linux

package main

import (
	"context"
	"fmt"
	"io/fs"
)

func scanGitContainmentDirEntries(ctx context.Context, dirPath, label string, visitedEntries *int, maxEntries int, fn func(name string, knownType fs.FileMode) error) error {
	return scanGitContainmentDirEntriesWithCounter(ctx, dirPath, label, gitEntryCounter{seq: visitedEntries}, maxEntries, fn)
}

func scanGitContainmentDirEntriesWithCounter(ctx context.Context, dirPath, label string, counter gitEntryCounter, maxEntries int, fn func(name string, knownType fs.FileMode) error) error {
	return walkDirEntriesUnsortedWithCounter(ctx, dirPath, label, counter, maxEntries, func(entry fs.DirEntry) error {
		typ := entry.Type()
		if typ.IsRegular() {
			if counter.active() {
				total := counter.add(1)
				if maxEntries > 0 && total > maxEntries {
					return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
				}
			}
			return nil
		}
		knownType := fs.FileMode(0)
		if typ&fs.ModeDir != 0 || typ&fs.ModeSymlink != 0 {
			knownType = typ
		}
		return fn(entry.Name(), knownType)
	})
}

func validateGitObjectsDirEntriesWithLimit(ctx context.Context, objectsDir, boundary string, visitedEntries *int, maxEntries int, visitedDirs map[string]bool, fp *gitValidationFingerprint) error {
	return validateGitObjectsDirEntriesPortable(ctx, objectsDir, boundary, visitedEntries, maxEntries, visitedDirs, fp)
}
