//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"syscall"
	"unsafe"
)

const (
	gitContainmentGetdentsBufSize = 32 * 1024

	linuxDirentInoOffset    = int(unsafe.Offsetof(syscall.Dirent{}.Ino))
	linuxDirentReclenOffset = int(unsafe.Offsetof(syscall.Dirent{}.Reclen))
	linuxDirentTypeOffset   = int(unsafe.Offsetof(syscall.Dirent{}.Type))
	linuxDirentNameOffset   = int(unsafe.Offsetof(syscall.Dirent{}.Name))
)

var gitContainmentGetdentsBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, gitContainmentGetdentsBufSize)
		return &b
	},
}

func openDirWithEINTR(dirPath string) (int, error) {
	for {
		fd, err := syscall.Open(dirPath, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
		if err != syscall.EINTR {
			return fd, err
		}
	}
}

func getdentsWithEINTR(fd int, buf []byte) (int, error) {
	for {
		n, err := syscall.Getdents(fd, buf)
		if err != syscall.EINTR {
			return n, err
		}
	}
}

func scanGitContainmentDirEntries(ctx context.Context, dirPath, label string, visitedEntries *int, maxEntries int, fn func(name string, knownType fs.FileMode) error) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	fd, err := openDirWithEINTR(dirPath)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil
		}
		return fmt.Errorf("failed to read %s directory %q: %w", label, dirPath, err)
	}
	defer func() { _ = syscall.Close(fd) }()

	bufPtr := gitContainmentGetdentsBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer gitContainmentGetdentsBufPool.Put(bufPtr)

	seenInDir := 0
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if maxEntries > 0 {
			if visitedEntries != nil && *visitedEntries > maxEntries {
				return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
			}
			if seenInDir > maxEntries {
				return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
			}
		}

		n, rerr := getdentsWithEINTR(fd, buf)
		if rerr != nil {
			if errors.Is(rerr, syscall.ENOENT) {
				return nil
			}
			return fmt.Errorf("failed to read %s directory %q: %w", label, dirPath, rerr)
		}
		if n <= 0 {
			return nil
		}
		if err := parseLinuxGitContainmentDirents(buf[:n], dirPath, label, &seenInDir, visitedEntries, maxEntries, fn); err != nil {
			return err
		}
	}
}

func parseLinuxGitContainmentDirents(buf []byte, dirPath, label string, seenInDir, visitedEntries *int, maxEntries int, fn func(name string, knownType fs.FileMode) error) error {
	for off := 0; off < len(buf); {
		if len(buf)-off < linuxDirentNameOffset {
			return fmt.Errorf("failed to read %s directory %q: truncated dirent header", label, dirPath)
		}
		rec := buf[off:]
		reclen := int(binary.NativeEndian.Uint16(rec[linuxDirentReclenOffset:]))
		if reclen < linuxDirentNameOffset || off+reclen > len(buf) {
			return fmt.Errorf("failed to read %s directory %q: invalid dirent reclen %d", label, dirPath, reclen)
		}
		ino := binary.NativeEndian.Uint64(rec[linuxDirentInoOffset:])
		dtype := rec[linuxDirentTypeOffset]
		nameBytes := rec[linuxDirentNameOffset:reclen]
		off += reclen

		if ino == 0 {
			continue
		}
		if nul := bytes.IndexByte(nameBytes, 0); nul >= 0 {
			nameBytes = nameBytes[:nul]
		}
		if len(nameBytes) == 0 ||
			(len(nameBytes) == 1 && nameBytes[0] == '.') ||
			(len(nameBytes) == 2 && nameBytes[0] == '.' && nameBytes[1] == '.') {
			continue
		}

		if seenInDir != nil {
			*seenInDir++
			if maxEntries > 0 && *seenInDir > maxEntries {
				return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
			}
		}

		if dtype == syscall.DT_REG {
			if visitedEntries != nil {
				*visitedEntries++
				if maxEntries > 0 && *visitedEntries > maxEntries {
					return fmt.Errorf("%s entry count exceeds limit (%d) at %q", label, maxEntries, dirPath)
				}
			}
			continue
		}

		var knownType fs.FileMode
		switch dtype {
		case syscall.DT_DIR:
			knownType = fs.ModeDir
		case syscall.DT_LNK:
			knownType = fs.ModeSymlink
		default:
			// DT_UNKNOWN, DT_FIFO, DT_CHR, DT_BLK, DT_SOCK, etc.: pass 0 so
			// validateGitPathContainmentWithType falls back to os.Lstat.
			knownType = 0
		}

		if err := fn(string(nameBytes), knownType); err != nil {
			return err
		}
	}
	return nil
}
