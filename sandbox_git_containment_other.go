//go:build !linux

package main

import (
	"context"
	"fmt"
	"io/fs"
)

func scanGitContainmentDirEntries(ctx context.Context, dirPath, label string, visitedEntries *int, maxEntries int, fn func(name string, knownType fs.FileMode) error) error {
	return walkDirEntriesUnsorted(ctx, dirPath, label, visitedEntries, maxEntries, func(entry fs.DirEntry) error {
		typ := entry.Type()
		if typ.IsRegular() {
			if visitedEntries != nil {
				*visitedEntries++
				if maxEntries > 0 && *visitedEntries > maxEntries {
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
