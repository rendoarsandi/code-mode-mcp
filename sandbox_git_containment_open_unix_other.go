//go:build unix && !linux

package main

import "os"

func openGitContainmentDirNoFollow(dirPath string) (*os.File, error) {
	return openGitContainmentDirNoFollowUnix(dirPath)
}
