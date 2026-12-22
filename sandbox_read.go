package main

import (
	"errors"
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
	remaining := int64(maxReadBytesPerExec)
	if s.ledger != nil {
		remaining = s.ledger.remainingReadBytes()
	}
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
	maxRead := readLimit + 1

	buf := dst[:0]
	if info.Mode().IsRegular() && info.Size() > 0 {
		need := int(info.Size()) + 1
		if int64(need) > maxRead {
			need = int(maxRead)
		}
		if cap(buf) < need {
			newCap := max(cap(buf)*2, need)
			if int64(newCap) > maxRead {
				newCap = int(maxRead)
			}
			buf = make([]byte, 0, newCap)
		}
	}

	var readErr error
	for int64(len(buf)) < maxRead {
		if len(buf) == cap(buf) {
			newCap := max(cap(buf)*2, 512)
			if int64(newCap) > maxRead {
				newCap = int(maxRead)
			}
			next := make([]byte, len(buf), newCap)
			copy(next, buf)
			buf = next
		}
		avail := cap(buf) - len(buf)
		rem := maxRead - int64(len(buf))
		if int64(avail) > rem {
			avail = int(rem)
		}
		n, err := f.Read(buf[len(buf) : len(buf)+avail])
		if n > 0 {
			buf = buf[:len(buf)+n]
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			readErr = err
			break
		}
	}

	if s.ledger != nil {
		if qErr := s.ledger.recordReadBytes(int64(len(buf))); qErr != nil {
			return nil, qErr
		}
	} else if int64(len(buf)) > remaining {
		return nil, readQuotaExceededError()
	}

	if readErr != nil {
		return nil, readErr
	}
	if int64(len(buf)) > remaining {
		return nil, readQuotaExceededError()
	}
	if maxFileBytes > 0 && int64(len(buf)) > maxFileBytes {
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

func (s *sandbox) readReaderForScanInto(r io.Reader, size int64, isRegular bool, dst []byte, maxFileBytes int64) ([]byte, int64, bool, error) {
	buf := dst[:0]
	if isRegular && maxFileBytes > 0 && size > maxFileBytes {
		return buf, 0, false, errFileTooLarge
	}

	remaining := int64(maxReadBytesPerExec)
	if s.ledger != nil {
		remaining = s.ledger.remainingReadBytes()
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
		buf, bytesRead, isBinary, _, readErr = readRegularForScanInto(r, buf, readLimit, size, true)
	} else {
		buf, bytesRead, isBinary, _, readErr = readStreamForScanInto(r, buf, readLimit, 0, true)
	}

	if s.ledger != nil {
		if qErr := s.ledger.recordReadBytes(bytesRead); qErr != nil {
			return buf, bytesRead, false, qErr
		}
	} else if bytesRead > remaining {
		return buf, bytesRead, false, readQuotaExceededError()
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
