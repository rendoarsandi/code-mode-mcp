//go:build unix

package main

import (
	"errors"
	"os"
	"syscall"
)

func openGitContainmentDirNoFollowUnix(dirPath string) (*os.File, error) {
	var (
		fd  int
		err error
	)
	for {
		fd, err = syscall.Open(dirPath, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EMLINK) {
			return nil, &gitContainmentDirOpenError{
				kind: gitContainmentDirOpenSymlink,
				path: dirPath,
				err:  err,
			}
		}
		if errors.Is(err, syscall.ENOTDIR) {
			// On Darwin/BSD, O_DIRECTORY|O_NOFOLLOW on a leaf symlink can return ENOTDIR.
			if fi, lerr := os.Lstat(dirPath); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
				return nil, &gitContainmentDirOpenError{
					kind: gitContainmentDirOpenSymlink,
					path: dirPath,
					err:  err,
				}
			}
			return nil, &gitContainmentDirOpenError{
				kind: gitContainmentDirOpenNotDir,
				path: dirPath,
				err:  err,
			}
		}
		return nil, err
	}
	return os.NewFile(uintptr(fd), dirPath), nil
}
