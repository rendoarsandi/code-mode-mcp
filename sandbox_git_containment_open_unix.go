//go:build unix

package main

import (
	"os"

	"code-mode-mcp/internal/safepath"
)

func openGitContainmentDirNoFollowUnix(dirPath string) (*os.File, error) {
	return safepath.OpenDirNoFollow(dirPath)
}
