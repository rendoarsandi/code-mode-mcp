//go:build !unix

package safepath

import "os"

// OpenDirNoFollow opens path as a read-only directory *os.File on non-Unix
// platforms using os.Lstat, os.Open, and post-open f.Stat().IsDir() validation.
func OpenDirNoFollow(path string) (*os.File, error) {
	return OpenDirNoFollowLstat(path)
}
