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

func (s *sandbox) readBoundedInto(r io.Reader, size int64, isRegular bool, dst []byte, maxFileBytes int64, stopOnNUL, precheckQuota bool) ([]byte, int64, bool, error) {
	buf := dst[:0]
	if isRegular && maxFileBytes > 0 && size > maxFileBytes {
		return buf, 0, false, errFileTooLarge
	}

	remaining := s.remainingReadQuota()
	if precheckQuota && isRegular && size > remaining {
		return buf, 0, false, readQuotaExceededError()
	}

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
		buf, bytesRead, isBinary, _, readErr = readRegularForScanInto(r, buf, readLimit, size, stopOnNUL)
	} else {
		buf, bytesRead, isBinary, _, readErr = readStreamForScanInto(r, buf, readLimit, 0, stopOnNUL)
	}

	if qErr := s.chargeReadQuota(bytesRead); qErr != nil {
		return buf, bytesRead, false, qErr
	}

	if readErr != nil {
		return buf, bytesRead, false, readErr
	}
	if stopOnNUL && isBinary {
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

func (s *sandbox) readOpenFileBoundedInto(f *os.File, info os.FileInfo, dst []byte, maxFileBytes int64) ([]byte, error) {
	buf, _, _, err := s.readBoundedInto(f, info.Size(), info.Mode().IsRegular(), dst, maxFileBytes, false, true)
	if err != nil {
		return nil, err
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

func (s *sandbox) readReaderForScanInto(r io.Reader, size int64, isRegular bool, dst []byte, maxFileBytes int64) ([]byte, int64, bool, error) {
	return s.readBoundedInto(r, size, isRegular, dst, maxFileBytes, true, false)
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
