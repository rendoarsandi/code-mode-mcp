package main

import (
	"bytes"
	"errors"
	"io"
	"sync"

	"code-mode-mcp/internal/safepath"
)

const maxStatLineCountBytes = 2 * 1024 * 1024

var (
	statNewlineByte = []byte{'\n'}
	statLineBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, readRangeBufSize)
			return &b
		},
	}
)

// countFileLinesForStat streams a regular file in 32 KiB chunks using a pooled
// buffer, aborts early if a NUL byte appears in the first 8 KiB (binary sniff),
// honors context cancellation, and charges bytes against the isolated stat scan
// budget on execLedger rather than the shared 64 MiB fileReadBytes quota.
func (s *sandbox) countFileLinesForStat(abs string, maxBytes int64) (int, bool) {
	if s.ctx != nil && s.ctx.Err() != nil {
		return 0, false
	}
	remaining := s.ledger.remainingStatScanBytes()
	f, info, err := safepath.OpenRegularFileReadOnly(abs)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	if info.Size() > maxBytes || info.Size() > remaining {
		return 0, false
	}
	return s.countReaderLinesForStat(f, maxBytes)
}

func (s *sandbox) countReaderLinesForStat(r io.Reader, maxBytes int64) (int, bool) {
	bufPtr := statLineBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer statLineBufPool.Put(bufPtr)

	var totalRead int64
	lines := 1
	for {
		if s.ctx != nil && s.ctx.Err() != nil {
			return 0, false
		}
		budgetRem := s.ledger.remainingStatScanBytes()
		fileRem := (maxBytes + 1) - totalRead
		if fileRem <= 0 {
			return 0, false
		}
		want := len(buf)
		if totalRead < scanStreamSniffBytes {
			if sniffRem := int(scanStreamSniffBytes - totalRead); sniffRem < want {
				want = sniffRem
			}
		}
		if int64(want) > fileRem {
			want = int(fileRem)
		}
		if int64(want) > budgetRem+1 {
			want = int(budgetRem + 1)
		}
		if want <= 0 {
			return 0, false
		}

		n, readErr := r.Read(buf[:want])
		if n > 0 {
			if err := s.ledger.recordStatScanBytes(int64(n)); err != nil {
				return 0, false
			}
			chunk := buf[:n]
			if totalRead < scanStreamSniffBytes && bytes.IndexByte(chunk, 0) != -1 {
				return 0, false
			}
			totalRead += int64(n)
			if totalRead > maxBytes {
				return 0, false
			}
			lines += bytes.Count(chunk, statNewlineByte)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return lines, true
			}
			return 0, false
		}
	}
}
