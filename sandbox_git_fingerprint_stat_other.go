//go:build !unix

package main

import "io/fs"

func fileStatDevIno(info fs.FileInfo) (dev uint64, ino uint64, ok bool) {
	return 0, 0, false
}
