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

func (s *sandbox) openRegularFileScan(abs string) (safepath.ScanFile, error) {
	if s.pinnedRoot != nil {
		return s.pinnedRoot.OpenRegularFileScan(abs)
	}
	realRoot, err := s.canonicalRoot()
	if err != nil {
		return safepath.ScanFile{}, err
	}
	return safepath.OpenRegularFileScanContained(realRoot, abs)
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
	f, info, err := s.openRegularFileReadOnly(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return s.readOpenFileBoundedInto(f, info, dst, maxFileBytes)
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

func (s *sandbox) readScanFileBoundedInto(f *safepath.ScanFile, dst []byte, maxFileBytes int64, chargeQuota bool) ([]byte, int64, bool, error) {
	buf := dst[:0]
	size := f.Size()
	if maxFileBytes > 0 && size > maxFileBytes {
		return buf, 0, false, errFileTooLarge
	}

	var remaining int64
	readLimit := maxFileBytes
	if chargeQuota {
		remaining = s.remainingReadQuota()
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
	if size > 0 {
		buf, bytesRead, isBinary, _, readErr = readScanFileForScanInto(f, buf, readLimit, size, true, true)
	} else {
		buf, bytesRead, isBinary, _, readErr = readScanFileForScanInto(f, buf, readLimit, 0, false, true)
	}

	if chargeQuota {
		if qErr := s.chargeReadQuota(bytesRead); qErr != nil {
			return buf, bytesRead, false, qErr
		}
	}

	if readErr != nil {
		return buf, bytesRead, false, readErr
	}
	if isBinary {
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

func (s *sandbox) readDiskFileForScanInto(abs string, dst []byte, maxFileBytes int64) ([]byte, int64, bool, error) {
	buf := dst[:0]
	f, err := s.openRegularFileScan(abs)
	if err != nil {
		return buf, 0, false, err
	}
	defer f.Close()
	return s.readScanFileBoundedInto(&f, buf, maxFileBytes, true)
}

func (s *sandbox) readDiskFileForScanRelInto(rel string, dst []byte, maxFileBytes int64) ([]byte, int64, bool, error) {
	buf := dst[:0]
	f, err := s.pinnedRoot.OpenRegularFileScanRel(rel)
	if err != nil {
		return buf, 0, false, err
	}
	defer f.Close()
	return s.readScanFileBoundedInto(&f, buf, maxFileBytes, true)
}

func (s *sandbox) readReaderForScanInto(r io.Reader, size int64, isRegular bool, dst []byte, maxFileBytes int64) ([]byte, int64, bool, error) {
	return s.readBoundedInto(r, size, isRegular, dst, maxFileBytes, true, false, true)
}

// readDiskFileForDeferredFormatInto re-reads a regular file that was already
// scanned during the current search call, preserving pinned-root containment
// and maxFileBytes bounds without double-charging s.readQuota.
func (s *sandbox) readDiskFileForDeferredFormatInto(abs string, dst []byte, maxFileBytes int64) ([]byte, bool, error) {
	buf := dst[:0]
	f, err := s.openRegularFileScan(abs)
	if err != nil {
		return buf, false, err
	}
	defer f.Close()
	buf, _, isBinary, readErr := s.readScanFileBoundedInto(&f, buf, maxFileBytes, false)
	return buf, isBinary, readErr
}

// readDiskFileForDeferredFormatRelInto re-reads a regular file by validated
// relative path against s.pinnedRoot without double-charging s.readQuota.
func (s *sandbox) readDiskFileForDeferredFormatRelInto(rel string, dst []byte, maxFileBytes int64) ([]byte, bool, error) {
	buf := dst[:0]
	f, err := s.pinnedRoot.OpenRegularFileScanRel(rel)
	if err != nil {
		return buf, false, err
	}
	defer f.Close()
	buf, _, isBinary, readErr := s.readScanFileBoundedInto(&f, buf, maxFileBytes, false)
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
