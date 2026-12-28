//go:build unix

package safepath

import (
	"os"
	"syscall"
)

func lstatPathKind(path string) (pathKind, error) {
	var (
		st  syscall.Stat_t
		err error
	)
	for {
		err = syscall.Lstat(path, &st)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		if err == syscall.ENOENT {
			return pathKindMissing, nil
		}
		return pathKindMissing, &os.PathError{Op: "lstat", Path: path, Err: err}
	}
	switch st.Mode & syscall.S_IFMT {
	case syscall.S_IFLNK:
		return pathKindSymlink, nil
	case syscall.S_IFDIR:
		return pathKindDir, nil
	default:
		return pathKindOther, nil
	}
}
