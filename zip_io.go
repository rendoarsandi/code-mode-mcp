package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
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

func readZipLineRangeCached(za *cachedZipArchive, fileIdx int, f *zip.File, ctx context.Context, ledger *execLedger, maxBytes, startLine, endLine int, hasEnd bool) (string, int, bool, error) {
	if hasEnd && startLine > endLine {
		return "", 0, false, nil
	}
	maxBytes = max(maxBytes, 0)

	rc, err := f.Open()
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

	rc, err := f.Open()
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
	return readZipFileForGrepIntoCachedWithLedger(nil, -1, f, nil, dst, maxBytes, stopOnNul)
}

func readZipFileForGrepIntoCached(za *cachedZipArchive, fileIdx int, f *zip.File, dst []byte, maxBytes int, stopOnNul bool) ([]byte, int64, bool, bool, error) {
	return readZipFileForGrepIntoCachedWithLedger(za, fileIdx, f, nil, dst, maxBytes, stopOnNul)
}

func readZipFileForGrepIntoCachedWithLedger(_ *cachedZipArchive, _ int, f *zip.File, _ *execLedger, dst []byte, maxBytes int, stopOnNul bool) ([]byte, int64, bool, bool, error) {
	buf := dst[:0]
	rc, err := f.Open()
	if err != nil {
		return buf, 0, false, false, err
	}
	defer rc.Close()
	return readStreamForScanInto(rc, buf, int64(maxBytes), zipEntrySizeHint(f), stopOnNul)
}
