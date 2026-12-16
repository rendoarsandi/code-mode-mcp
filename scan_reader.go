package main

import (
	"bytes"
	"errors"
	"io"
)

const (
	scanStreamSniffBytes   = 8 * 1024
	scanStreamChunkBytes   = 32 * 1024
	scanStreamMaxHintBytes = 64 * 1024
)

// readStreamForScanInto reads up to maxBytes+1 bytes from r into dst[:0],
// reusing the caller's scratch backing array when capacity permits.
// When stopOnNul is true, it reads in a two-phase pattern: an initial sniff
// window up to scanStreamSniffBytes followed by bounded scanStreamChunkBytes
// chunks, aborting immediately if a NUL byte appears before index maxBytes.
// Any NUL byte at the overflow sentinel index maxBytes is ignored so oversized
// streams are reported via exceeded rather than misclassified as binary.
func readStreamForScanInto(r io.Reader, dst []byte, maxBytes int64, sizeHint int64, stopOnNul bool) ([]byte, int64, bool, bool, error) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	buf := dst[:0]
	maxRead := maxBytes + 1
	sniffLimit := min(int64(scanStreamSniffBytes), maxRead)

	initCap := sniffLimit
	if !stopOnNul && sizeHint > 0 && maxBytes > 0 {
		hint := min(sizeHint, maxBytes, int64(scanStreamMaxHintBytes))
		if hint < maxRead {
			hint++
		}
		if hint > initCap {
			initCap = hint
		}
	}
	if int64(cap(buf)) < initCap {
		buf = make([]byte, 0, int(initCap))
	}

	grewPastSniff := !stopOnNul
	for int64(len(buf)) < maxRead {
		if stopOnNul && !grewPastSniff && int64(len(buf)) >= sniffLimit {
			grewPastSniff = true
			if sizeHint > 0 {
				hint := min(sizeHint, maxBytes, int64(scanStreamMaxHintBytes))
				if hint < maxRead {
					hint++
				}
				if int64(cap(buf)) < hint {
					next := make([]byte, len(buf), int(hint))
					copy(next, buf)
					buf = next
				}
			}
		}

		if len(buf) == cap(buf) {
			newCap := max(int64(cap(buf))*2, 512)
			if newCap > maxRead {
				newCap = maxRead
			}
			next := make([]byte, len(buf), int(newCap))
			copy(next, buf)
			buf = next
		}

		avail := cap(buf) - len(buf)
		rem := maxRead - int64(len(buf))
		if int64(avail) > rem {
			avail = int(rem)
		}
		if stopOnNul {
			if !grewPastSniff {
				sniffRem := sniffLimit - int64(len(buf))
				if int64(avail) > sniffRem {
					avail = int(sniffRem)
				}
			} else if avail > scanStreamChunkBytes {
				avail = scanStreamChunkBytes
			}
		}

		n, readErr := r.Read(buf[len(buf) : len(buf)+avail])
		if n > 0 {
			prevLen := len(buf)
			buf = buf[:prevLen+n]
			if stopOnNul {
				checkEnd := min(int64(len(buf)), maxBytes)
				if checkEnd > int64(prevLen) && bytes.IndexByte(buf[prevLen:int(checkEnd)], 0) != -1 {
					return buf, int64(len(buf)), true, false, nil
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return buf, int64(len(buf)), false, false, readErr
		}
	}

	bytesRead := int64(len(buf))
	return buf, bytesRead, false, bytesRead > maxBytes, nil
}
