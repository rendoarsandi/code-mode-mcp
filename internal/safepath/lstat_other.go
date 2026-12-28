//go:build !unix

package safepath

import (
	"errors"
	"os"
)

func lstatPathKind(path string) (pathKind, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return pathKindMissing, nil
		}
		return pathKindMissing, err
	}
	mode := fi.Mode()
	if mode&os.ModeSymlink != 0 {
		return pathKindSymlink, nil
	}
	if mode.IsDir() {
		return pathKindDir, nil
	}
	return pathKindOther, nil
}
