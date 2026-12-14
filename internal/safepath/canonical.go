package safepath

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const maxSymlinkHops = 40

// ResolveCanonicalPath walks up target component by component until
// filepath.EvalSymlinks succeeds on an existing ancestor directory, then
// reattaches the non-existent suffix segments. Dangling symlinks are followed
// via os.Readlink (bounded by maxSymlinkHops) so their resolved target is
// validated rather than treated as a plain non-existent path. Non-ErrNotExist
// errors (e.g., symlink loops or permission errors) fail closed.
func ResolveCanonicalPath(target string) (string, error) {
	cur := filepath.Clean(target)
	var suffixRev []string
	hops := 0

	joinWithSuffix := func(base string) string {
		if len(suffixRev) == 0 {
			return filepath.Clean(base)
		}
		parts := make([]string, 0, 1+len(suffixRev))
		parts = append(parts, base)
		for i := len(suffixRev) - 1; i >= 0; i-- {
			parts = append(parts, suffixRev[i])
		}
		return filepath.Clean(filepath.Join(parts...))
	}

	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return joinWithSuffix(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}

		fi, lerr := os.Lstat(cur)
		if lerr == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				linkTarget, rerr := os.Readlink(cur)
				if rerr != nil {
					return "", rerr
				}
				if !filepath.IsAbs(linkTarget) {
					parentReal, perr := filepath.EvalSymlinks(filepath.Dir(cur))
					if perr != nil {
						return "", perr
					}
					linkTarget = filepath.Join(parentReal, linkTarget)
				}
				hops++
				if hops > maxSymlinkHops {
					return "", fmt.Errorf("too many levels of symbolic links resolving %q", target)
				}
				cur = joinWithSuffix(linkTarget)
				suffixRev = suffixRev[:0]
				continue
			}
			// cur exists and is not a symlink, yet EvalSymlinks returned ErrNotExist.
			// Fail closed rather than assuming safety.
			return "", err
		}
		if !errors.Is(lerr, os.ErrNotExist) {
			return "", lerr
		}

		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		suffixRev = append(suffixRev, filepath.Base(cur))
		cur = parent
	}
}

// RelWithinRoot computes the path of target relative to root and reports
// whether target is contained within root (including root itself). It fails
// closed on filepath.Rel errors and rejects ".." or "../"-prefixed relative
// paths while allowing legitimate filenames starting with ".." (such as
// "..env.local").
func RelWithinRoot(root, target string) (string, bool) {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// IsWithinRoot reports whether target is contained within root (including root
// itself).
func IsWithinRoot(root, target string) bool {
	_, ok := RelWithinRoot(root, target)
	return ok
}
