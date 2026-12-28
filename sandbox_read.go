package main

import (
	"io"
	"os"

	"code-mode-mcp/internal/safepath"
)

func (s *sandbox) openRegularFileReadOnly(abs string) (*os.File, os.FileInfo, error) {
	if s.pinnedRoot != nil {
		return s.pinnedRoot.OpenRegularFileReadOnly(abs)
	}
	realRoot, err := s.canonicalRoot()
	if err != nil {
		return nil, nil, err
	}
	return safepath.OpenRegularFileReadOnlyContained(realRoot, abs)
}

func (s *sandbox) openRegularFileRaw(abs string) (*safepath.RegularFile, error) {
	if s.pinnedRoot != nil {
		return s.pinnedRoot.OpenRegularFileRaw(abs)
	}
	realRoot, err := s.canonicalRoot()
	if err != nil {
		return nil, err
	}
	return safepath.OpenRegularFileRawContained(realRoot, abs)
}

func (s *sandbox) openDirReadOnly(abs string) (*os.File, error) {
	if s.pinnedRoot != nil {
		return s.pinnedRoot.OpenDirReadOnly(abs)
	}
	realRoot, err := s.canonicalRoot()
	if err != nil {
		return nil, err
	}
	return safepath.OpenDirReadOnlyContained(realRoot, abs)
}

func (s *sandbox) lstatPath(abs string) (os.FileInfo, error) {
	if s.pinnedRoot != nil {
		return s.pinnedRoot.Lstat(abs)
	}
	realRoot, err := s.canonicalRoot()
	if err != nil {
		return nil, err
	}
	return safepath.LstatContained(realRoot, abs)
}

func (s *sandbox) readDiskFileBoundedInto(abs string, dst []byte, maxFileBytes int64) ([]byte, error) {
	f, err := s.openRegularFileRaw(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf, _, _, err := s.readBoundedInto(f, f.Size(), true, dst, maxFileBytes, false, true, true)
	if err != nil {
		return nil, err
	}
	return buf, nil
}

func (s *sandbox) readDiskFileRawBoundedInto(abs string, dst []byte, maxFileBytes int64) ([]byte, error) {
	buf := dst[:0]
	f, err := s.openRegularFileRaw(abs)
	if err != nil {
		return buf, err
	}
	defer f.Close()
	buf, _, _, err = s.readBoundedInto(f, f.Size(), true, buf, maxFileBytes, false, true, true)
	return buf, err
}

func (s *sandbox) readBoundedInto(r io.Reader, size int64, isRegular bool, dst []byte, maxFileBytes int64, stopOnNUL, precheckQuota, chargeQuota bool) ([]byte, int64, bool, error) {
	buf := dst[:0]
	if isRegular && maxFileBytes > 0 && size > maxFileBytes {
		return buf, 0, false, errFileTooLarge
	}

	var remaining int64
	readLimit := maxFileBytes
	if chargeQuota {
		remaining = s.remainingReadQuota()
		if precheckQuota && isRegular && size > remaining {
			return buf, 0, false, readQuotaExceededError()
		}
		readLimit = remaining
		if maxFileBytes > 0 && maxFileBytes < readLimit {
			readLimit = maxFileBytes
		}
	}

	var (
		bytesRead int64
		isBinary  bool
		readErr   error
	)
	if isRegular && size > 0 {
		buf, bytesRead, isBinary, _, readErr = readRegularForScanInto(r, buf, readLimit, size, stopOnNUL)
	} else {
		buf, bytesRead, isBinary, _, readErr = readStreamForScanInto(r, buf, readLimit, 0, stopOnNUL)
	}

	if chargeQuota {
		if qErr := s.chargeReadQuota(bytesRead); qErr != nil {
			return buf, bytesRead, false, qErr
		}
	}

	if readErr != nil {
		return buf, bytesRead, false, readErr
	}
	if stopOnNUL && isBinary {
		return buf, bytesRead, true, nil
	}
	if chargeQuota && bytesRead > remaining {
		return buf, bytesRead, false, readQuotaExceededError()
	}
	if maxFileBytes > 0 && bytesRead > maxFileBytes {
		return buf, bytesRead, false, errFileTooLarge
	}
	if buf == nil {
		buf = []byte{}
	}
	return buf, bytesRead, false, nil
}

func (s *sandbox) readOpenFileBoundedInto(f *os.File, info os.FileInfo, dst []byte, maxFileBytes int64) ([]byte, error) {
	buf, _, _, err := s.readBoundedInto(f, info.Size(), info.Mode().IsRegular(), dst, maxFileBytes, false, true, true)
	if err != nil {
		return nil, err
	}
	return buf, nil
}

func (s *sandbox) readReaderUnchargedBounded(r io.Reader, size int64, isRegular bool, maxFileBytes int64) ([]byte, error) {
	if maxFileBytes <= 0 {
		maxFileBytes = maxPreBatchSnapshotBytes
	}
	if isRegular && size > maxFileBytes {
		return nil, errFileTooLarge
	}
	var dst []byte
	if isRegular && size > 0 {
		dst = make([]byte, 0, int(size+1))
	}
	buf, _, _, err := s.readBoundedInto(r, size, isRegular, dst, maxFileBytes, false, false, false)
	if err != nil {
		return nil, err
	}
	return buf, nil
}

// readOpenFileUnchargedBounded reads an already-opened file into a pre-sized
// buffer bounded by maxFileBytes without charging s.ledger read quota.
func (s *sandbox) readOpenFileUnchargedBounded(f *os.File, info os.FileInfo, maxFileBytes int64) ([]byte, error) {
	return s.readReaderUnchargedBounded(f, info.Size(), info.Mode().IsRegular(), maxFileBytes)
}

// readRawFileUnchargedBounded reads an already-opened raw regular file into a
// pre-sized buffer bounded by maxFileBytes without charging s.ledger read quota.
func (s *sandbox) readRawFileUnchargedBounded(f *safepath.RegularFile, maxFileBytes int64) ([]byte, error) {
	return s.readReaderUnchargedBounded(f, f.Size(), true, maxFileBytes)
}

func (s *sandbox) readDiskFileForScanInto(abs string, dst []byte, maxFileBytes int64) ([]byte, int64, bool, error) {
	buf := dst[:0]
	f, err := s.openRegularFileRaw(abs)
	if err != nil {
		return buf, 0, false, err
	}
	defer f.Close()
	return s.readReaderForScanInto(f, f.Size(), true, buf, maxFileBytes)
}

func (s *sandbox) readReaderForScanInto(r io.Reader, size int64, isRegular bool, dst []byte, maxFileBytes int64) ([]byte, int64, bool, error) {
	return s.readBoundedInto(r, size, isRegular, dst, maxFileBytes, true, false, true)
}

// readDiskFileForDeferredFormatInto re-reads a regular file that was already
// scanned during the current search call, preserving pinned-root containment
// and maxFileBytes bounds without double-charging s.readQuota.
func (s *sandbox) readDiskFileForDeferredFormatInto(abs string, dst []byte, maxFileBytes int64) ([]byte, bool, error) {
	buf := dst[:0]
	f, err := s.openRegularFileRaw(abs)
	if err != nil {
		return buf, false, err
	}
	defer f.Close()
	buf, _, isBinary, readErr := s.readBoundedInto(f, f.Size(), true, buf, maxFileBytes, true, false, false)
	return buf, isBinary, readErr
}

func (s *sandbox) readDiskFileBounded(abs string) ([]byte, error) {
	return s.readDiskFileBoundedInto(abs, nil, 0)
}

func (s *sandbox) readFileBytes(abs string) ([]byte, error) {
	if data, ok := s.staged[abs]; ok {
		return data, nil
	}
	return s.readDiskFileBounded(abs)
}

func (s *sandbox) remainingReadQuota() int64 {
	return s.ledger.remainingReadBytes()
}

func (s *sandbox) chargeReadQuota(n int64) error {
	return s.ledger.recordReadBytes(n)
}
