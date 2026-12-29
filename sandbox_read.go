package main

import (
	"errors"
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

func (s *sandbox) openRegularFileRawInto(abs string, dst *safepath.RegularFile) error {
	if dst == nil {
		return errors.New("safepath: nil regular file destination")
	}
	if s.pinnedRoot != nil {
		return s.pinnedRoot.OpenRegularFileRawInto(abs, dst)
	}
	realRoot, err := s.canonicalRoot()
	if err != nil {
		_ = dst.Close()
		return err
	}
	return safepath.OpenRegularFileRawContainedInto(realRoot, abs, dst)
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
	var rf safepath.RegularFile
	if err := s.openRegularFileRawInto(abs, &rf); err != nil {
		return nil, err
	}
	defer rf.Close()
	buf, _, _, err := s.readRegularFileBoundedInto(&rf, rf.Size(), dst, maxFileBytes, false, true, true)
	if err != nil {
		return nil, err
	}
	return buf, nil
}

func (s *sandbox) readDiskFileRawBoundedInto(abs string, dst []byte, maxFileBytes int64) ([]byte, error) {
	buf := dst[:0]
	var rf safepath.RegularFile
	if err := s.openRegularFileRawInto(abs, &rf); err != nil {
		return buf, err
	}
	defer rf.Close()
	buf, _, _, err := s.readRegularFileBoundedInto(&rf, rf.Size(), buf, maxFileBytes, false, true, true)
	return buf, err
}

func (s *sandbox) prepareBoundedRead(size int64, isRegular bool, maxFileBytes int64, precheckQuota, chargeQuota bool) (int64, int64, error) {
	if isRegular && maxFileBytes > 0 && size > maxFileBytes {
		return 0, 0, errFileTooLarge
	}
	if !chargeQuota {
		return 0, maxFileBytes, nil
	}
	remaining := s.remainingReadQuota()
	if precheckQuota && isRegular && size > remaining {
		return remaining, 0, readQuotaExceededError()
	}
	readLimit := remaining
	if maxFileBytes > 0 && maxFileBytes < readLimit {
		readLimit = maxFileBytes
	}
	return remaining, readLimit, nil
}

func (s *sandbox) finishBoundedRead(buf []byte, bytesRead int64, isBinary bool, readErr error, maxFileBytes, remaining int64, stopOnNUL, chargeQuota bool) ([]byte, int64, bool, error) {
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

func (s *sandbox) readRegularFileBoundedInto(rf *safepath.RegularFile, size int64, dst []byte, maxFileBytes int64, stopOnNUL, precheckQuota, chargeQuota bool) ([]byte, int64, bool, error) {
	buf := dst[:0]
	remaining, readLimit, err := s.prepareBoundedRead(size, true, maxFileBytes, precheckQuota, chargeQuota)
	if err != nil {
		return buf, 0, false, err
	}
	var (
		bytesRead int64
		isBinary  bool
		readErr   error
	)
	if size > 0 {
		buf, bytesRead, isBinary, _, readErr = readRegularFileForScanInto(rf, buf, readLimit, size, true, stopOnNUL)
	} else {
		buf, bytesRead, isBinary, _, readErr = readRegularFileForScanInto(rf, buf, readLimit, 0, false, stopOnNUL)
	}
	return s.finishBoundedRead(buf, bytesRead, isBinary, readErr, maxFileBytes, remaining, stopOnNUL, chargeQuota)
}

func readBoundedInto[R io.Reader](s *sandbox, r R, size int64, isRegular bool, dst []byte, maxFileBytes int64, stopOnNUL, precheckQuota, chargeQuota bool) ([]byte, int64, bool, error) {
	buf := dst[:0]
	remaining, readLimit, err := s.prepareBoundedRead(size, isRegular, maxFileBytes, precheckQuota, chargeQuota)
	if err != nil {
		return buf, 0, false, err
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
	return s.finishBoundedRead(buf, bytesRead, isBinary, readErr, maxFileBytes, remaining, stopOnNUL, chargeQuota)
}

func (s *sandbox) readOpenFileBoundedInto(f *os.File, info os.FileInfo, dst []byte, maxFileBytes int64) ([]byte, error) {
	buf, _, _, err := readBoundedInto(s, f, info.Size(), info.Mode().IsRegular(), dst, maxFileBytes, false, true, true)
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
	buf, _, _, err := readBoundedInto(s, r, size, isRegular, dst, maxFileBytes, false, false, false)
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
	if maxFileBytes <= 0 {
		maxFileBytes = maxPreBatchSnapshotBytes
	}
	size := f.Size()
	if size > maxFileBytes {
		return nil, errFileTooLarge
	}
	var dst []byte
	if size > 0 {
		dst = make([]byte, 0, int(size+1))
	}
	buf, _, _, err := s.readRegularFileBoundedInto(f, size, dst, maxFileBytes, false, false, false)
	if err != nil {
		return nil, err
	}
	return buf, nil
}

func (s *sandbox) readDiskFileForScanInto(abs string, dst []byte, maxFileBytes int64) ([]byte, int64, bool, error) {
	buf := dst[:0]
	var rf safepath.RegularFile
	if err := s.openRegularFileRawInto(abs, &rf); err != nil {
		return buf, 0, false, err
	}
	defer rf.Close()
	return s.readRegularFileBoundedInto(&rf, rf.Size(), buf, maxFileBytes, true, false, true)
}

func (s *sandbox) readReaderForScanInto(r io.Reader, size int64, isRegular bool, dst []byte, maxFileBytes int64) ([]byte, int64, bool, error) {
	return readBoundedInto(s, r, size, isRegular, dst, maxFileBytes, true, false, true)
}

// readDiskFileForDeferredFormatInto re-reads a regular file that was already
// scanned during the current search call, preserving pinned-root containment
// and maxFileBytes bounds without double-charging s.readQuota.
func (s *sandbox) readDiskFileForDeferredFormatInto(abs string, dst []byte, maxFileBytes int64) ([]byte, bool, error) {
	buf := dst[:0]
	var rf safepath.RegularFile
	if err := s.openRegularFileRawInto(abs, &rf); err != nil {
		return buf, false, err
	}
	defer rf.Close()
	buf, _, isBinary, readErr := s.readRegularFileBoundedInto(&rf, rf.Size(), buf, maxFileBytes, true, false, false)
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
