package main

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"errors"
	"hash"
	"hash/crc32"
	"io"
	"path/filepath"
	"regexp"
	"strings"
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

type zipQuotaRawReader struct {
	r          io.Reader
	ctx        context.Context
	ledger     *execLedger
	rawCharged int64
}

func (q *zipQuotaRawReader) Read(p []byte) (int, error) {
	if err := zipCtxErr(q.ctx); err != nil {
		return 0, err
	}
	if q.ledger != nil {
		rem := q.ledger.remainingReadBytes()
		if int64(len(p)) > rem+1 {
			p = p[:rem+1]
		}
	}
	n, err := q.r.Read(p)
	if n > 0 && q.ledger != nil {
		q.rawCharged += int64(n)
		if qErr := q.ledger.recordReadBytes(int64(n)); qErr != nil {
			return 0, qErr
		}
	}
	return n, err
}

type zipQuotaEntryReader struct {
	r                io.Reader
	closer           io.Closer
	rawQ             *zipQuotaRawReader
	ctx              context.Context
	ledger           *execLedger
	uncompressedRead int64
	crc              hash.Hash32
	wantCRC          uint32
	verifyCRC        bool
	eofVerified      bool
}

func (e *zipQuotaEntryReader) Read(p []byte) (int, error) {
	if err := zipCtxErr(e.ctx); err != nil {
		return 0, err
	}
	if e.ledger != nil && len(p) > 0 {
		rem := e.ledger.remainingReadBytes()
		credit := max(e.rawQ.rawCharged-e.uncompressedRead, 0)
		maxStep := credit + rem + 1
		if maxStep < int64(len(p)) {
			p = p[:maxStep]
		}
	}
	n, err := e.r.Read(p)
	if n > 0 {
		if e.verifyCRC && e.crc != nil {
			_, _ = e.crc.Write(p[:n])
		}
		e.uncompressedRead += int64(n)
		if e.ledger != nil && e.uncompressedRead > e.rawQ.rawCharged {
			delta := e.uncompressedRead - e.rawQ.rawCharged
			e.rawQ.rawCharged += delta
			if qErr := e.ledger.recordReadBytes(delta); qErr != nil {
				return 0, qErr
			}
		}
	}
	if err == io.EOF && e.verifyCRC && !e.eofVerified {
		e.eofVerified = true
		if e.crc != nil && e.crc.Sum32() != e.wantCRC {
			return n, zip.ErrChecksum
		}
	}
	return n, err
}

func (e *zipQuotaEntryReader) Close() error {
	if e.closer != nil {
		return e.closer.Close()
	}
	return nil
}

// openZipEntryWithQuota opens a ZIP entry while accounting both compressed disk
// reads and uncompressed output bytes against ledger (charging max(compressed,
// uncompressed) live without double-charging normal entries) and honoring ctx.
func openZipEntryWithQuota(f *zip.File, ctx context.Context, ledger *execLedger) (io.ReadCloser, error) {
	if err := zipCtxErr(ctx); err != nil {
		return nil, err
	}
	if ledger == nil && ctx == nil {
		return f.Open()
	}
	if f.Method == zip.Store || f.Method == zip.Deflate {
		raw, err := f.OpenRaw()
		if err != nil {
			return nil, err
		}
		rawQ := &zipQuotaRawReader{r: raw, ctx: ctx, ledger: ledger}
		var (
			src    io.Reader = rawQ
			closer io.Closer
		)
		if f.Method == zip.Deflate {
			fl := flate.NewReader(rawQ)
			src = fl
			closer = fl
		}
		return &zipQuotaEntryReader{
			r:         src,
			closer:    closer,
			rawQ:      rawQ,
			ctx:       ctx,
			ledger:    ledger,
			crc:       crc32.NewIEEE(),
			wantCRC:   f.CRC32,
			verifyCRC: true,
		}, nil
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	return &zipQuotaEntryReader{
		r:      rc,
		closer: rc,
		rawQ:   &zipQuotaRawReader{},
		ctx:    ctx,
		ledger: ledger,
	}, nil
}

func readZipLineRangeCached(za *cachedZipArchive, fileIdx int, f *zip.File, ctx context.Context, ledger *execLedger, maxBytes, startLine, endLine int, hasEnd bool) (string, int, bool, error) {
	if hasEnd && startLine > endLine {
		return "", 0, false, nil
	}
	maxBytes = max(maxBytes, 0)

	rc, err := openZipEntryWithQuota(f, ctx, ledger)
	if err != nil {
		return "", 0, false, err
	}
	defer rc.Close()

	limited := &zipMaxBytesReader{r: rc, remaining: int64(maxBytes)}
	text, lineCount, err := streamLineRange(limited, ctx, nil, startLine, endLine, hasEnd, lineRangePlain)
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
		data, _, isBinary, exceeded, err := readZipFileForGrepIntoCachedWithCtxLedger(za, cand.fileIdx, cand.file, ctx, ledger, scratch, readLimit, !includeBinary)
		if err != nil {
			if errors.Is(err, errReadQuotaExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return 0, data, err
			}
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
	return readZipFileLimitedCachedWithCtxLedger(za, fileIdx, f, nil, ledger, maxBytes)
}

func readZipFileLimitedCachedWithCtxLedger(za *cachedZipArchive, fileIdx int, f *zip.File, ctx context.Context, ledger *execLedger, maxBytes int) ([]byte, int64, bool, error) {
	maxBytes = max(maxBytes, 0)

	rc, err := openZipEntryWithQuota(f, ctx, ledger)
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

func zipEntrySizeHint(f *zip.File) int64 {
	if f == nil || f.UncompressedSize64 == 0 || f.UncompressedSize64 > scanStreamSniffBytes {
		return 0
	}
	return int64(f.UncompressedSize64)
}

func readZipFileForGrepInto(f *zip.File, dst []byte, maxBytes int, stopOnNul bool) ([]byte, int64, bool, bool, error) {
	return readZipFileForGrepIntoCachedWithCtxLedger(nil, -1, f, nil, nil, dst, maxBytes, stopOnNul)
}

func readZipFileForGrepIntoCached(za *cachedZipArchive, fileIdx int, f *zip.File, dst []byte, maxBytes int, stopOnNul bool) ([]byte, int64, bool, bool, error) {
	return readZipFileForGrepIntoCachedWithCtxLedger(za, fileIdx, f, nil, nil, dst, maxBytes, stopOnNul)
}

func readZipFileForGrepIntoCachedWithLedger(za *cachedZipArchive, fileIdx int, f *zip.File, ledger *execLedger, dst []byte, maxBytes int, stopOnNul bool) ([]byte, int64, bool, bool, error) {
	return readZipFileForGrepIntoCachedWithCtxLedger(za, fileIdx, f, nil, ledger, dst, maxBytes, stopOnNul)
}

func readZipFileForGrepIntoCachedWithCtxLedger(_ *cachedZipArchive, _ int, f *zip.File, ctx context.Context, ledger *execLedger, dst []byte, maxBytes int, stopOnNul bool) ([]byte, int64, bool, bool, error) {
	buf := dst[:0]
	rc, err := openZipEntryWithQuota(f, ctx, ledger)
	if err != nil {
		return buf, 0, false, false, err
	}
	defer rc.Close()
	return readStreamForScanInto(rc, buf, int64(maxBytes), zipEntrySizeHint(f), stopOnNul)
}
