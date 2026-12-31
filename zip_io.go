package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

type zipGrepHit struct {
	Entry string `json:"entry"`
	Line  int    `json:"line"`
	Text  string `json:"text"`
}

type zipEntryOutcome uint8

const (
	zipEntryScanned zipEntryOutcome = iota
	zipEntrySkippedLarge
	zipEntrySkippedBinary
)

type zipGrepCandidate struct {
	file                *zip.File
	fileIdx             int
	name                string
	headerSkippedBefore int
}

func zipCtxErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

var errZipEntryExceedsMaxBytes = errors.New("zip entry exceeds maxBytes")

type zipMaxBytesReader struct {
	r         io.Reader
	remaining int64
	exceeded  bool
}

func (m *zipMaxBytesReader) Read(p []byte) (int, error) {
	if m.exceeded {
		return 0, errZipEntryExceedsMaxBytes
	}
	if int64(len(p)) > m.remaining+1 {
		p = p[:m.remaining+1]
	}
	n, err := m.r.Read(p)
	if int64(n) > m.remaining {
		m.remaining = 0
		m.exceeded = true
		return n, errZipEntryExceedsMaxBytes
	}
	m.remaining -= int64(n)
	return n, err
}

func readZipLineRange(f *zip.File, ctx context.Context, ledger *execLedger, maxBytes, startLine, endLine int, hasEnd bool) (string, int, bool, error) {
	return readZipLineRangeCached(nil, -1, f, ctx, ledger, maxBytes, startLine, endLine, hasEnd)
}

func readZipLineRangeCached(za *cachedZipArchive, fileIdx int, f *zip.File, ctx context.Context, ledger *execLedger, maxBytes, startLine, endLine int, hasEnd bool) (string, int, bool, error) {
	if hasEnd && startLine > endLine {
		return "", 0, false, nil
	}
	maxBytes = max(maxBytes, 0)

	if canUseDirectZipReader(za, f) {
		dataOffset, err := za.entryDataOffset(fileIdx, f)
		if err != nil {
			return "", 0, false, err
		}
		compSize := int64(f.CompressedSize64)
		if dataOffset >= 0 && dataOffset <= math.MaxInt64-compSize {
			rawR, release, err := acquirePooledZipReader(za.file, dataOffset, compSize, f.Method)
			if err != nil {
				return "", 0, false, err
			}
			defer release()

			vr := &zipDirectVerifyReader{
				r:          rawR,
				ra:         za.file,
				dataOffset: dataOffset,
				compSize:   compSize,
				f:          f,
			}
			limited := &zipMaxBytesReader{r: vr, remaining: int64(maxBytes)}
			text, lineCount, err := streamLineRange(limited, ctx, ledger, startLine, endLine, hasEnd, lineRangePlain)
			if err != nil {
				if errors.Is(err, errZipEntryExceedsMaxBytes) {
					return "", 0, true, nil
				}
				return "", 0, false, err
			}
			if limited.exceeded {
				return "", 0, true, nil
			}
			if vr.err != nil && !errors.Is(vr.err, io.EOF) {
				return "", 0, false, vr.err
			}
			return text, lineCount, false, nil
		}
	}

	rc, err := openZipEntryFallback(za, fileIdx, f, ledger)
	if err != nil {
		return "", 0, false, err
	}
	defer rc.Close()

	limited := &zipMaxBytesReader{r: rc, remaining: int64(maxBytes)}
	text, lineCount, err := streamLineRange(limited, ctx, ledger, startLine, endLine, hasEnd, lineRangePlain)
	if err != nil {
		if errors.Is(err, errZipEntryExceedsMaxBytes) {
			return "", 0, true, nil
		}
		return "", 0, false, err
	}
	if limited.exceeded {
		return "", 0, true, nil
	}
	return text, lineCount, false, nil
}

func zipArchiveHasMatchingEntry(
	ctx context.Context,
	zr *zip.Reader,
	includeGlob compiledGlob,
	ignoreGlobs compiledGlobSet,
) (bool, error) {
	inspectedEntries := 0
	for _, f := range zr.File {
		if err := zipCtxErr(ctx); err != nil {
			return false, err
		}
		if inspectedEntries >= maxZipMaxEntries {
			break
		}
		inspectedEntries++
		if f.FileInfo().IsDir() {
			continue
		}
		name := filepath.ToSlash(f.Name)
		matchName := strings.TrimPrefix(name, "./")
		if ignoreGlobs.MatchNormalized(matchName) {
			continue
		}
		if includeGlob.MatchNormalized(matchName) {
			return true, nil
		}
	}
	return false, nil
}

func collectZipGrepCandidates(
	ctx context.Context,
	zr *zip.Reader,
	includeGlob compiledGlob,
	ignoreGlobs compiledGlobSet,
) ([]zipGrepCandidate, bool, int, error) {
	pendingHeaderSkipped := 0
	entryCapTruncated := false
	inspectedEntries := 0
	candidates := make([]zipGrepCandidate, 0, min(len(zr.File), maxZipMaxEntries))
	for fileIdx, f := range zr.File {
		if err := zipCtxErr(ctx); err != nil {
			return nil, false, 0, err
		}
		if inspectedEntries >= maxZipMaxEntries {
			entryCapTruncated = true
			break
		}
		inspectedEntries++
		if f.FileInfo().IsDir() {
			continue
		}
		name := filepath.ToSlash(f.Name)
		matchName := strings.TrimPrefix(name, "./")
		if ignoreGlobs.MatchNormalized(matchName) {
			continue
		}
		if !includeGlob.MatchNormalized(matchName) {
			continue
		}
		if f.UncompressedSize64 > uint64(defaultZipMaxReadBytes) {
			pendingHeaderSkipped++
			continue
		}
		candidates = append(candidates, zipGrepCandidate{
			file:                f,
			fileIdx:             fileIdx,
			name:                name,
			headerSkippedBefore: pendingHeaderSkipped,
		})
		pendingHeaderSkipped = 0
	}
	return candidates, entryCapTruncated, pendingHeaderSkipped, nil
}

func summarizeZipGrepSkips(
	candidates []zipGrepCandidate,
	outcomes []zipEntryOutcome,
	perEntry [][]zipGrepHit,
	maxCount int,
	hitTruncated bool,
	trailingHeaderSkipped int,
) (skippedLarge int, skippedBinary int) {
	seenHits := 0
	for i, cand := range candidates {
		skippedLarge += cand.headerSkippedBefore
		switch outcomes[i] {
		case zipEntrySkippedLarge:
			skippedLarge++
		case zipEntrySkippedBinary:
			skippedBinary++
		}
		if hitTruncated && seenHits+len(perEntry[i]) > maxCount {
			break
		}
		seenHits += len(perEntry[i])
	}
	if !hitTruncated {
		skippedLarge += trailingHeaderSkipped
	}
	return skippedLarge, skippedBinary
}

func grepZipArchive(
	ctx context.Context,
	ledger *execLedger,
	zr *zip.Reader,
	re *regexp.Regexp,
	includeGlob compiledGlob,
	ignoreGlobs compiledGlobSet,
	maxCount int,
	includeBinary bool,
) ([]zipGrepHit, bool, int, int, error) {
	return grepZipArchiveWithCache(ctx, ledger, zr, nil, re, includeGlob, ignoreGlobs, maxCount, includeBinary)
}

func grepZipArchiveWithCache(
	ctx context.Context,
	ledger *execLedger,
	zr *zip.Reader,
	za *cachedZipArchive,
	re *regexp.Regexp,
	includeGlob compiledGlob,
	ignoreGlobs compiledGlobSet,
	maxCount int,
	includeBinary bool,
) ([]zipGrepHit, bool, int, int, error) {
	candidates, entryCapTruncated, trailingHeaderSkipped, err := collectZipGrepCandidates(ctx, zr, includeGlob, ignoreGlobs)
	if err != nil {
		return nil, false, 0, 0, err
	}

	n := len(candidates)
	if n == 0 {
		return []zipGrepHit{}, entryCapTruncated, trailingHeaderSkipped, 0, nil
	}

	if za != nil && za.reader != zr {
		za = nil
	}
	if za != nil {
		za.ensureDataOffsets()
	}

	matcher := newGrepMatcher(re)
	perEntry := make([][]zipGrepHit, n)
	outcomes := make([]zipEntryOutcome, n)

	quotaErr := runParallelScan(ctx, n, maxCount, func(idx int, scratch []byte) (int, []byte, error) {
		cand := candidates[idx]
		readLimit := defaultZipMaxReadBytes
		if ledger != nil {
			if rem := ledger.remainingReadBytes(); rem < int64(readLimit) {
				readLimit = int(rem)
			}
		}
		data, bytesRead, isBinary, exceeded, err := readZipFileForGrepIntoCachedWithLedger(za, cand.fileIdx, cand.file, ledger, scratch, readLimit, !includeBinary)
		if ledger != nil && bytesRead > 0 {
			if qErr := ledger.recordReadBytes(bytesRead); qErr != nil {
				return 0, data, qErr
			}
		}
		if err != nil {
			return 0, data, nil
		}
		if isBinary {
			outcomes[idx] = zipEntrySkippedBinary
			return 0, data, nil
		}
		if exceeded {
			outcomes[idx] = zipEntrySkippedLarge
			return 0, data, nil
		}

		var local []zipGrepHit
		matcher.scanLines(data, func(lineNum int, lineBytes []byte) bool {
			trimmed := strings.TrimSpace(string(lineBytes))
			if len(trimmed) > 200 {
				trimmed = trimmed[:200] + "..."
			}
			local = append(local, zipGrepHit{
				Entry: cand.name,
				Line:  lineNum,
				Text:  trimmed,
			})
			return maxCount <= 0 || len(local) <= maxCount
		})
		perEntry[idx] = local
		return len(local), data, nil
	})

	if quotaErr != nil {
		return nil, false, 0, 0, quotaErr
	}
	if err := zipCtxErr(ctx); err != nil {
		return nil, false, 0, 0, err
	}

	hits, hitTruncated := flattenSearchResults(perEntry, maxCount)
	skippedLarge, skippedBinary := summarizeZipGrepSkips(candidates, outcomes, perEntry, maxCount, hitTruncated, trailingHeaderSkipped)

	return hits, hitTruncated || entryCapTruncated, skippedLarge, skippedBinary, nil
}

func readZipFileLimited(f *zip.File, maxBytes int) ([]byte, int64, bool, error) {
	return readZipFileLimitedCachedWithLedger(nil, -1, f, nil, maxBytes)
}

func readZipFileLimitedCached(za *cachedZipArchive, fileIdx int, f *zip.File, maxBytes int) ([]byte, int64, bool, error) {
	return readZipFileLimitedCachedWithLedger(za, fileIdx, f, nil, maxBytes)
}

func readZipFileLimitedCachedWithLedger(za *cachedZipArchive, fileIdx int, f *zip.File, ledger *execLedger, maxBytes int) ([]byte, int64, bool, error) {
	maxBytes = max(maxBytes, 0)

	if canUseDirectZipReader(za, f) {
		dataOffset, err := za.entryDataOffset(fileIdx, f)
		if err != nil {
			return nil, 0, false, err
		}
		compSize := int64(f.CompressedSize64)
		if dataOffset >= 0 && dataOffset <= math.MaxInt64-compSize {
			rawR, release, err := acquirePooledZipReader(za.file, dataOffset, compSize, f.Method)
			if err != nil {
				return nil, 0, false, err
			}
			defer release()

			limit := int64(maxBytes) + 1
			var buf bytes.Buffer
			if f.UncompressedSize64 > 0 && maxBytes > 0 {
				const maxHint = 64 * 1024
				hint := min(f.UncompressedSize64, uint64(maxBytes), uint64(maxHint)) + bytes.MinRead
				buf.Grow(int(hint))
			}
			bytesRead, err := buf.ReadFrom(io.LimitReader(rawR, limit))
			if err != nil {
				return nil, bytesRead, false, err
			}
			data := buf.Bytes()
			if len(data) > maxBytes {
				return nil, bytesRead, true, nil
			}
			if uint64(len(data)) > f.UncompressedSize64 {
				return nil, bytesRead, false, zip.ErrFormat
			}
			if uint64(len(data)) < f.UncompressedSize64 {
				return nil, bytesRead, false, io.ErrUnexpectedEOF
			}
			if (f.Flags&0x8 != 0 || f.CRC32 != 0) && crc32.ChecksumIEEE(data) != f.CRC32 {
				return nil, bytesRead, false, zip.ErrChecksum
			}
			if f.Flags&0x8 != 0 {
				if ddErr := verifyZipDataDescriptor(za.file, dataOffset+compSize, f.CRC32); ddErr != nil {
					return nil, bytesRead, false, ddErr
				}
			}
			return data, bytesRead, false, nil
		}
	}

	rc, err := openZipEntryFallback(za, fileIdx, f, ledger)
	if err != nil {
		return nil, 0, false, err
	}
	defer rc.Close()

	limit := int64(maxBytes) + 1
	var buf bytes.Buffer
	if f.UncompressedSize64 > 0 && maxBytes > 0 {
		const maxHint = 64 * 1024
		hint := min(f.UncompressedSize64, uint64(maxBytes), uint64(maxHint)) + bytes.MinRead
		buf.Grow(int(hint))
	}
	bytesRead, err := buf.ReadFrom(io.LimitReader(rc, limit))
	if err != nil {
		return nil, bytesRead, false, err
	}
	data := buf.Bytes()
	if len(data) > maxBytes {
		return nil, bytesRead, true, nil
	}
	return data, bytesRead, false, nil
}

type zipSectionReader struct {
	r     io.ReaderAt
	off   int64
	limit int64
}

func (s *zipSectionReader) reset(r io.ReaderAt, off, n int64) {
	s.r = r
	s.off = off
	s.limit = off + n
}

func (s *zipSectionReader) Read(p []byte) (int, error) {
	if s.off >= s.limit {
		return 0, io.EOF
	}
	if rem := s.limit - s.off; int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := s.r.ReadAt(p, s.off)
	s.off += int64(n)
	if err == nil && s.off >= s.limit {
		return n, io.EOF
	}
	return n, err
}

var zipSectionReaderPool = sync.Pool{
	New: func() any {
		return new(zipSectionReader)
	},
}

type zipDeflateReader struct {
	sr zipSectionReader
	br *bufio.Reader
	fr io.ReadCloser
}

var zipDeflateReaderPool = sync.Pool{
	New: func() any {
		br := bufio.NewReader(nil)
		return &zipDeflateReader{
			br: br,
			fr: flate.NewReader(br),
		}
	},
}

type zipDirectVerifyReader struct {
	r          io.Reader
	ra         io.ReaderAt
	dataOffset int64
	compSize   int64
	f          *zip.File
	crc        uint32
	nread      uint64
	err        error
}

func (v *zipDirectVerifyReader) Read(p []byte) (int, error) {
	if v.err != nil {
		return 0, v.err
	}
	n, err := v.r.Read(p)
	if n > 0 {
		v.crc = crc32.Update(v.crc, crc32.IEEETable, p[:n])
		v.nread += uint64(n)
	}
	if err == io.EOF {
		if v.nread > v.f.UncompressedSize64 {
			err = zip.ErrFormat
		} else if v.nread < v.f.UncompressedSize64 {
			err = io.ErrUnexpectedEOF
		} else if (v.f.Flags&0x8 != 0 || v.f.CRC32 != 0) && v.crc != v.f.CRC32 {
			err = zip.ErrChecksum
		} else if v.f.Flags&0x8 != 0 {
			if ddErr := verifyZipDataDescriptor(v.ra, v.dataOffset+v.compSize, v.f.CRC32); ddErr != nil {
				err = ddErr
			}
		}
	}
	if err != nil {
		v.err = err
	}
	return n, err
}

func canUseDirectZipReader(za *cachedZipArchive, f *zip.File) bool {
	return za != nil && za.file != nil &&
		!strings.HasSuffix(f.Name, "/") &&
		(f.Method == zip.Store || f.Method == zip.Deflate) &&
		f.CompressedSize64 <= uint64(math.MaxInt64)
}

func acquirePooledZipReader(r io.ReaderAt, dataOffset, compSize int64, method uint16) (io.Reader, func(), error) {
	switch method {
	case zip.Store:
		sr := zipSectionReaderPool.Get().(*zipSectionReader)
		sr.reset(r, dataOffset, compSize)
		return sr, func() {
			sr.r = nil
			zipSectionReaderPool.Put(sr)
		}, nil
	case zip.Deflate:
		d := zipDeflateReaderPool.Get().(*zipDeflateReader)
		d.sr.reset(r, dataOffset, compSize)
		d.br.Reset(&d.sr)
		if resetErr := d.fr.(flate.Resetter).Reset(d.br, nil); resetErr != nil {
			d.sr.r = nil
			d.br.Reset(nil)
			return nil, nil, resetErr
		}
		return d.fr, func() {
			d.sr.r = nil
			d.br.Reset(nil)
			_ = d.fr.(flate.Resetter).Reset(d.br, nil)
			zipDeflateReaderPool.Put(d)
		}, nil
	default:
		return nil, nil, zip.ErrAlgorithm
	}
}

func openZipEntryFallback(za *cachedZipArchive, fileIdx int, f *zip.File, ledger *execLedger) (io.ReadCloser, error) {
	// Only call f.Open() directly when this archive owns meta.initReader.
	// Shared globalZipMetaCache hits (!za.ownsInitReader) must never read
	// through another turn's initReader FD (which may close concurrently).
	if za.canUseMetaReader() {
		rc, err := f.Open()
		if err == nil || !errors.Is(err, os.ErrClosed) || za == nil || za.file == nil {
			return rc, err
		}
	}
	if za == nil || za.file == nil {
		return nil, os.ErrClosed
	}
	remQuota := ledger.remainingReadBytes()
	br := newBoundedZipInitReader(za.file, maxZipCentralDirBytes, remQuota, 0, nil)
	zr, zerr := zip.NewReader(br, za.size)
	br.disable()
	if ledger != nil && br.diskBytesRead > 0 {
		if qErr := ledger.recordReadBytes(br.diskBytesRead); qErr != nil {
			return nil, qErr
		}
	}
	if br.limitErr != nil {
		return nil, br.limitErr
	}
	if zerr != nil {
		return nil, zerr
	}
	if fileIdx >= 0 && fileIdx < len(zr.File) && zr.File[fileIdx].Name == f.Name {
		return zr.File[fileIdx].Open()
	}
	for _, candidate := range zr.File {
		if candidate.Name == f.Name {
			return candidate.Open()
		}
	}
	return nil, zip.ErrFormat
}

func verifyZipDataDescriptor(r io.ReaderAt, offset int64, expectedCRC uint32) error {
	const (
		dataDescriptorLen       = 16
		dataDescriptorSignature = 0x08074b50
	)
	var buf [dataDescriptorLen]byte
	n, err := r.ReadAt(buf[:], offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if n < 12 {
		return io.ErrUnexpectedEOF
	}
	crcOff := 0
	if binary.LittleEndian.Uint32(buf[0:4]) == dataDescriptorSignature {
		if n < 16 {
			return io.ErrUnexpectedEOF
		}
		crcOff = 4
	}
	if binary.LittleEndian.Uint32(buf[crcOff:crcOff+4]) != expectedCRC {
		return zip.ErrChecksum
	}
	return nil
}

func zipEntrySizeHint(f *zip.File) int64 {
	if f.UncompressedSize64 > 0 {
		const maxSizeHint = uint64(1<<63 - 1)
		return int64(min(f.UncompressedSize64, maxSizeHint))
	}
	return 0
}

func readZipFileForGrepInto(f *zip.File, dst []byte, maxBytes int, stopOnNul bool) ([]byte, int64, bool, bool, error) {
	return readZipFileForGrepIntoCachedWithLedger(nil, -1, f, nil, dst, maxBytes, stopOnNul)
}

func readZipFileForGrepIntoCached(za *cachedZipArchive, fileIdx int, f *zip.File, dst []byte, maxBytes int, stopOnNul bool) ([]byte, int64, bool, bool, error) {
	return readZipFileForGrepIntoCachedWithLedger(za, fileIdx, f, nil, dst, maxBytes, stopOnNul)
}

func readZipFileForGrepIntoCachedWithLedger(za *cachedZipArchive, fileIdx int, f *zip.File, ledger *execLedger, dst []byte, maxBytes int, stopOnNul bool) ([]byte, int64, bool, bool, error) {
	if canUseDirectZipReader(za, f) {
		dataOffset, err := za.entryDataOffset(fileIdx, f)
		if err != nil {
			return dst[:0], 0, false, false, err
		}
		compSize := int64(f.CompressedSize64)
		if dataOffset >= 0 && dataOffset <= math.MaxInt64-compSize {
			return readZipFileDirectForGrepInto(za.file, dataOffset, compSize, f, dst, maxBytes, stopOnNul)
		}
	}

	buf := dst[:0]
	rc, err := openZipEntryFallback(za, fileIdx, f, ledger)
	if err != nil {
		return buf, 0, false, false, err
	}
	defer rc.Close()

	return readStreamForScanInto(rc, buf, int64(maxBytes), zipEntrySizeHint(f), stopOnNul)
}

func readZipFileDirectForGrepInto(r io.ReaderAt, dataOffset, compSize int64, f *zip.File, dst []byte, maxBytes int, stopOnNul bool) ([]byte, int64, bool, bool, error) {
	buf := dst[:0]
	sizeHint := zipEntrySizeHint(f)

	var (
		data      []byte
		bytesRead int64
		isBinary  bool
		exceeded  bool
		err       error
	)

	if f.Method == zip.Store || f.Method == zip.Deflate {
		rawR, release, acqErr := acquirePooledZipReader(r, dataOffset, compSize, f.Method)
		if acqErr != nil {
			return buf, 0, false, false, acqErr
		}
		defer release()
		data, bytesRead, isBinary, exceeded, err = readStreamForScanInto(rawR, buf, int64(maxBytes), sizeHint, stopOnNul)
	} else {
		rc, openErr := f.Open()
		if openErr != nil {
			return buf, 0, false, false, openErr
		}
		defer rc.Close()
		return readStreamForScanInto(rc, buf, int64(maxBytes), sizeHint, stopOnNul)
	}

	if err != nil || isBinary || exceeded {
		return data, bytesRead, isBinary, exceeded, err
	}

	if uint64(len(data)) > f.UncompressedSize64 {
		return data, bytesRead, false, false, zip.ErrFormat
	}
	if uint64(len(data)) < f.UncompressedSize64 {
		return data, bytesRead, false, false, io.ErrUnexpectedEOF
	}
	if (f.Flags&0x8 != 0 || f.CRC32 != 0) && crc32.ChecksumIEEE(data) != f.CRC32 {
		return data, bytesRead, false, false, zip.ErrChecksum
	}
	if f.Flags&0x8 != 0 {
		if ddErr := verifyZipDataDescriptor(r, dataOffset+compSize, f.CRC32); ddErr != nil {
			return data, bytesRead, false, false, ddErr
		}
	}
	return data, bytesRead, false, false, nil
}
