package main

import (
	"io"
	"os"

	"code-mode-mcp/internal/safepath"
)

func (s *sandbox) readDiskFileBoundedInto(abs string, dst []byte, maxFileBytes int64) ([]byte, error) {
	f, info, err := safepath.OpenRegularFileReadOnly(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return s.readOpenFileBoundedInto(f, info, dst, maxFileBytes)
}

func (s *sandbox) readOpenFileBoundedInto(f *os.File, info os.FileInfo, dst []byte, maxFileBytes int64) ([]byte, error) {
	remaining := s.remainingReadQuota()
	if info.Mode().IsRegular() {
		if maxFileBytes > 0 && info.Size() > maxFileBytes {
			return nil, errFileTooLarge
		}
		if info.Size() > remaining {
			return nil, readQuotaExceededError()
		}
	}

	readLimit := remaining
	if maxFileBytes > 0 && maxFileBytes < readLimit {
		readLimit = maxFileBytes
	}

	var (
		buf       []byte
		bytesRead int64
		readErr   error
	)
	if info.Mode().IsRegular() && info.Size() > 0 {
		buf, bytesRead, _, _, readErr = readRegularForScanInto(f, dst[:0], readLimit, info.Size(), false)
	} else {
		buf, bytesRead, _, _, readErr = readStreamForScanInto(f, dst[:0], readLimit, 0, false)
	}

	if qErr := s.chargeReadQuota(bytesRead); qErr != nil {
		return nil, qErr
	}

	if readErr != nil {
		return nil, readErr
	}
	if bytesRead > remaining {
		return nil, readQuotaExceededError()
	}
	if maxFileBytes > 0 && bytesRead > maxFileBytes {
		return nil, errFileTooLarge
	}
	if buf == nil {
		buf = []byte{}
	}
	return buf, nil
}

func (s *sandbox) readDiskFileForScanInto(abs string, dst []byte, maxFileBytes int64) ([]byte, int64, bool, error) {
	buf := dst[:0]
	f, err := safepath.OpenRegularFileRaw(abs)
	if err != nil {
		return buf, 0, false, err
	}
	defer f.Close()
	return s.readReaderForScanInto(f, f.Size(), true, buf, maxFileBytes)
}

// readDiskFileForDeferredFormatInto re-reads a regular file that was already
// scanned during the current search call, preserving symlink/FIFO containment
// and maxFileBytes bounds without double-charging s.readQuota.
func (s *sandbox) readDiskFileForDeferredFormatInto(abs string, dst []byte, maxFileBytes int64) ([]byte, bool, error) {
	buf := dst[:0]
	f, err := safepath.OpenRegularFileRaw(abs)
	if err != nil {
		return buf, false, err
	}
	defer f.Close()

	size := f.Size()
	if maxFileBytes > 0 && size > maxFileBytes {
		return buf, false, errFileTooLarge
	}

	var (
		bytesRead int64
		isBinary  bool
		readErr   error
	)
	if size > 0 {
		buf, bytesRead, isBinary, _, readErr = readRegularForScanInto(f, buf, maxFileBytes, size, true)
	} else {
		buf, bytesRead, isBinary, _, readErr = readStreamForScanInto(f, buf, maxFileBytes, 0, true)
	}
	if readErr != nil {
		return buf, false, readErr
	}
	if isBinary {
		return buf, true, nil
	}
	if maxFileBytes > 0 && bytesRead > maxFileBytes {
		return buf, false, errFileTooLarge
	}
	if buf == nil {
		buf = []byte{}
	}
	return buf, false, nil
}

func (s *sandbox) readReaderForScanInto(r io.Reader, size int64, isRegular bool, dst []byte, maxFileBytes int64) ([]byte, int64, bool, error) {
	buf := dst[:0]
	if isRegular && maxFileBytes > 0 && size > maxFileBytes {
		return buf, 0, false, errFileTooLarge
	}

	remaining := s.remainingReadQuota()

	readLimit := remaining
	if maxFileBytes > 0 && maxFileBytes < readLimit {
		readLimit = maxFileBytes
	}

	var (
		bytesRead int64
		isBinary  bool
		readErr   error
	)
	if isRegular && size > 0 {
		buf, bytesRead, isBinary, _, readErr = readRegularForScanInto(r, buf, readLimit, size, true)
	} else {
		buf, bytesRead, isBinary, _, readErr = readStreamForScanInto(r, buf, readLimit, 0, true)
	}

	if qErr := s.chargeReadQuota(bytesRead); qErr != nil {
		return buf, bytesRead, false, qErr
	}

	if readErr != nil {
		return buf, bytesRead, false, readErr
	}
	if isBinary {
		return buf, bytesRead, true, nil
	}
	if bytesRead > remaining {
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
	if s.ledger != nil {
		return s.ledger.remainingReadBytes()
	}
	return maxReadBytesPerExec
}

func (s *sandbox) chargeReadQuota(n int64) error {
	if s.ledger != nil {
		return s.ledger.recordReadBytes(n)
	}
	if n > maxReadBytesPerExec {
		return readQuotaExceededError()
	}
	return nil
}
