package main

import (
	"bytes"
	"errors"
	"io"

	"code-mode-mcp/internal/safepath"
)

const (
	scanStreamSniffBytes      = 8 * 1024
	scanStreamChunkBytes      = 32 * 1024
	scanStreamMaxHintBytes    = 64 * 1024
	scanSmallFileReadMaxBytes = 64 * 1024
)

// readStreamForScanInto reads up to maxBytes+1 bytes from r into dst[:0],
// reusing the caller's scratch backing array when capacity permits.
// When stopOnNul is true, it reads in a two-phase pattern: an initial sniff
// window up to scanStreamSniffBytes followed by bounded scanStreamChunkBytes
// chunks, aborting immediately if a NUL byte appears before index maxBytes.
// Any NUL byte at the overflow sentinel index maxBytes is ignored so oversized
// streams are reported via exceeded rather than misclassified as binary.
func readStreamForScanInto[R io.Reader](r R, dst []byte, maxBytes int64, sizeHint int64, stopOnNul bool) ([]byte, int64, bool, bool, error) {
	return readForScanInto(r, dst, maxBytes, sizeHint, false, stopOnNul)
}

// readRegularForScanInto reads a regular file whose known f.Stat() size is
// fileSize. When fileSize fits within scanSmallFileReadMaxBytes and maxBytes,
// it uses a single-read fast path requesting fileSize+1 bytes to avoid a
// trailing EOF syscall while still detecting concurrent file growth, truncation,
// and NUL bytes in the loaded slice. Larger files fall back to the two-phase
// sniff and chunked streaming loop.
func readRegularForScanInto[R io.Reader](r R, dst []byte, maxBytes int64, fileSize int64, stopOnNul bool) ([]byte, int64, bool, bool, error) {
	return readForScanInto(r, dst, maxBytes, fileSize, true, stopOnNul)
}

// readRegularFileForScanInto is a concrete *safepath.RegularFile specialization
// of readForScanInto. Calling rf.Read directly avoids Go's GC-shape dictionary
// indirection on generic [R io.Reader] methods, keeping stack-allocated
// safepath.RegularFile values on the stack.
func readRegularFileForScanInto(rf *safepath.RegularFile, dst []byte, maxBytes int64, sizeHint int64, exactRegular bool, stopOnNul bool) ([]byte, int64, bool, bool, error) {
	maxBytes = max(maxBytes, 0)
	buf := dst[:0]
	maxRead := maxBytes + 1
	sniffLimit := min(int64(scanStreamSniffBytes), maxRead)

	if exactRegular && sizeHint > 0 && sizeHint <= scanSmallFileReadMaxBytes && sizeHint <= maxBytes {
		needCap := sizeHint + 1
		if int64(cap(buf)) < needCap {
			buf = make([]byte, 0, int(needCap))
		}
		n, readErr := rf.Read(buf[:int(needCap)])
		if n > 0 {
			buf = buf[:n]
			if stopOnNul {
				checkEnd := min(int64(n), maxBytes)
				if checkEnd > 0 && bytes.IndexByte(buf[:int(checkEnd)], 0) != -1 {
					return buf, int64(n), true, false, nil
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return buf, int64(len(buf)), false, false, nil
			}
			return buf, int64(len(buf)), false, false, readErr
		}
		if int64(n) == sizeHint {
			return buf, int64(n), false, false, nil
		}
	}

	initCap := sniffLimit
	if sizeHint > 0 && maxBytes > 0 && (!stopOnNul || sizeHint <= scanSmallFileReadMaxBytes) {
		hint := min(sizeHint, maxBytes, int64(scanStreamMaxHintBytes))
		if hint < maxRead {
			hint++
		}
		initCap = max(initCap, hint)
	}
	if int64(cap(buf)) < initCap {
		next := make([]byte, len(buf), int(initCap))
		copy(next, buf)
		buf = next
	}

	grewPastSniff := !stopOnNul || int64(len(buf)) >= sniffLimit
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
			newCap := min(max(int64(cap(buf))*2, 512), maxRead)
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
			} else {
				avail = min(avail, scanStreamChunkBytes)
			}
		}

		n, readErr := rf.Read(buf[len(buf) : len(buf)+avail])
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

func readForScanInto[R io.Reader](r R, dst []byte, maxBytes int64, sizeHint int64, exactRegular bool, stopOnNul bool) ([]byte, int64, bool, bool, error) {
	maxBytes = max(maxBytes, 0)
	buf := dst[:0]
	maxRead := maxBytes + 1
	sniffLimit := min(int64(scanStreamSniffBytes), maxRead)

	// Fast path for small regular files with a known f.Stat() size: read up to
	// sizeHint+1 bytes in a single syscall. On an unchanged regular file this
	// returns exactly sizeHint bytes (no +1 byte present), avoiding a second
	// read syscall to observe io.EOF while still detecting concurrent growth
	// (n > sizeHint) or truncation/short reads (n < sizeHint).
	if exactRegular && sizeHint > 0 && sizeHint <= scanSmallFileReadMaxBytes && sizeHint <= maxBytes {
		needCap := sizeHint + 1
		if int64(cap(buf)) < needCap {
			buf = make([]byte, 0, int(needCap))
		}
		n, readErr := r.Read(buf[:int(needCap)])
		if n > 0 {
			buf = buf[:n]
			if stopOnNul {
				checkEnd := min(int64(n), maxBytes)
				if checkEnd > 0 && bytes.IndexByte(buf[:int(checkEnd)], 0) != -1 {
					return buf, int64(n), true, false, nil
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return buf, int64(len(buf)), false, false, nil
			}
			return buf, int64(len(buf)), false, false, readErr
		}
		if int64(n) == sizeHint {
			return buf, int64(n), false, false, nil
		}
		// File grew (n > sizeHint) or shrank/short-read (n < sizeHint):
		// fall through to the streaming loop with buf[:n] already populated.
	}

	initCap := sniffLimit
	if sizeHint > 0 && maxBytes > 0 && (!stopOnNul || sizeHint <= scanSmallFileReadMaxBytes) {
		hint := min(sizeHint, maxBytes, int64(scanStreamMaxHintBytes))
		if hint < maxRead {
			hint++
		}
		initCap = max(initCap, hint)
	}
	if int64(cap(buf)) < initCap {
		next := make([]byte, len(buf), int(initCap))
		copy(next, buf)
		buf = next
	}

	grewPastSniff := !stopOnNul || int64(len(buf)) >= sniffLimit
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
			newCap := min(max(int64(cap(buf))*2, 512), maxRead)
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
			} else {
				avail = min(avail, scanStreamChunkBytes)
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
