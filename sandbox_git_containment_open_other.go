//go:build !unix

package main

import "os"

func openGitContainmentDirNoFollow(dirPath string) (*os.File, error) {
	return openGitContainmentDirNoFollowLstat(dirPath)
}
