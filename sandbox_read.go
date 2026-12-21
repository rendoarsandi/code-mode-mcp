package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"code-mode-mcp/internal/safepath"

	"github.com/dop251/goja"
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

const (
	readSmartMinWindowBytes = 4096
	readSmartMaxWindowBytes = 16384
)

func readAtMost(r io.Reader, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := r.Read(buf[total:])
		if n > 0 {
			total += n
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return total, nil
			}
			return total, err
		}
		if n == 0 {
			return total, nil
		}
	}
	return total, nil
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

func (s *sandbox) readSmartBoundedFromOpenFile(f *os.File, rel string, fileSize int64, opts readSmartOptions, shareHint int) (readSmartEntry, error) {
	budget := shareHint
	if budget <= 0 || budget > opts.MaxBytes {
		budget = opts.MaxBytes
	}
	windowCap := int64(min(max(budget, readSmartMinWindowBytes), readSmartMaxWindowBytes))

	headCap := windowCap
	if opts.HeadLines <= 0 {
		headCap = 0
	}
	headCap = min(headCap, fileSize)

	var headBuf []byte
	if headCap > 0 {
		if headCap > s.remainingReadQuota() {
			return readSmartEntry{}, readQuotaExceededError()
		}
		headBuf = make([]byte, headCap)
		headN, err := readAtMost(f, headBuf)
		if qErr := s.chargeReadQuota(int64(headN)); qErr != nil {
			return readSmartEntry{}, qErr
		}
		if err != nil {
			return readSmartEntry{}, err
		}
		headBuf = headBuf[:headN]
		if int64(headN) >= fileSize {
			return readSmartEntry{Rel: rel, Data: headBuf}, nil
		}
	}

	tailCap := windowCap
	if opts.TailLines <= 0 {
		tailCap = 0
	}
	var tailBuf []byte
	if tailCap > 0 && int64(len(headBuf)) < fileSize {
		tailStart := fileSize - tailCap
		if tailStart <= int64(len(headBuf)) {
			// Tail window meets or overlaps headBuf; read the remaining bytes once to avoid double-reading.
			remBytes := fileSize - int64(len(headBuf))
			if remBytes > s.remainingReadQuota() {
				return readSmartEntry{}, readQuotaExceededError()
			}
			remBuf := make([]byte, remBytes)
			remN, err := readAtMost(f, remBuf)
			if qErr := s.chargeReadQuota(int64(remN)); qErr != nil {
				return readSmartEntry{}, qErr
			}
			if err != nil {
				return readSmartEntry{}, err
			}
			full := make([]byte, len(headBuf)+remN)
			copy(full, headBuf)
			copy(full[len(headBuf):], remBuf[:remN])
			return readSmartEntry{Rel: rel, Data: full}, nil
		}

		if tailCap > s.remainingReadQuota() {
			return readSmartEntry{}, readQuotaExceededError()
		}
		if _, err := f.Seek(tailStart, io.SeekStart); err != nil {
			return readSmartEntry{}, err
		}
		tailBuf = make([]byte, tailCap)
		tailN, err := readAtMost(f, tailBuf)
		if qErr := s.chargeReadQuota(int64(tailN)); qErr != nil {
			return readSmartEntry{}, qErr
		}
		if err != nil {
			return readSmartEntry{}, err
		}
		tailBuf = tailBuf[:tailN]
	}

	return readSmartEntry{
		Rel:       rel,
		Bounded:   true,
		ByteSize:  fileSize,
		HeadLines: extractBoundedHeadLines(headBuf, opts.HeadLines, int64(len(headBuf)) < fileSize),
		TailLines: extractBoundedTailLines(tailBuf, true, opts.TailLines),
	}, nil
}

func (s *sandbox) readSmartEntry(abs, rel string, opts readSmartOptions, shareHint int) (readSmartEntry, error) {
	if data, ok := s.staged[abs]; ok {
		return readSmartEntry{Rel: rel, Data: data}, nil
	}
	f, info, err := safepath.OpenRegularFileReadOnly(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && opts.Optional {
			return readSmartEntry{Rel: rel, Missing: true}, nil
		}
		return readSmartEntry{}, err
	}
	defer f.Close()

	needsSymbols := opts.Symbols && supportsSymbolExtraction(rel)
	if !needsSymbols && info.Size() > int64(opts.MaxBytes) {
		return s.readSmartBoundedFromOpenFile(f, rel, info.Size(), opts, shareHint)
	}

	data, err := s.readOpenFileBoundedInto(f, info, nil, 0)
	if err != nil {
		return readSmartEntry{}, err
	}
	return readSmartEntry{Rel: rel, Data: data}, nil
}

func (s *sandbox) readSmartEntryMetadataOnly(abs, rel string, opts readSmartOptions) (readSmartEntry, error) {
	if data, ok := s.staged[abs]; ok {
		return readSmartEntry{Rel: rel, Bounded: true, ByteSize: int64(len(data))}, nil
	}
	f, info, err := safepath.OpenRegularFileReadOnly(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && opts.Optional {
			return readSmartEntry{Rel: rel, Missing: true}, nil
		}
		return readSmartEntry{}, err
	}
	_ = f.Close()
	return readSmartEntry{Rel: rel, Bounded: true, ByteSize: info.Size()}, nil
}

func prepareSmartEntryWithSymbols(entry readSmartEntry, opts readSmartOptions, shareHint int) readSmartEntry {
	if !opts.Symbols || entry.Missing || entry.Bounded || !supportsSymbolExtraction(entry.Rel) {
		return entry
	}
	lineCount := bytes.Count(entry.Data, []byte{'\n'}) + 1
	if lineCount <= opts.MaxLines {
		hdrLen := len(fmt.Sprintf("=== %s (%d lines, %d bytes) ===\n", entry.Rel, lineCount, len(entry.Data)))
		fullBytes := hdrLen + numberedLinesByteLen(len(entry.Data), lineCount) + 1
		if fullBytes <= shareHint {
			return entry
		}
	}
	if strings.EqualFold(filepath.Ext(entry.Rel), ".go") {
		if syms, ok := extractGoSymbolsFromBytes(entry.Rel, entry.Data); ok {
			entry.Symbols = syms
			entry.SymbolsReady = true
			return entry
		}
		text := string(entry.Data)
		lines := strings.Split(text, "\n")
		entry.Lines = lines
		entry.Symbols = extractSymbolsFromLinesNonAST(entry.Rel, ".go", lines)
		entry.SymbolsReady = true
		return entry
	}
	text := string(entry.Data)
	lines := strings.Split(text, "\n")
	entry.Lines = lines
	entry.Symbols = extractSymbolsWithText(entry.Rel, text, lines)
	entry.SymbolsReady = true
	return entry
}

func recordFirstErrIdx(firstErr *atomic.Int64, idx int) {
	target := int64(idx)
	for {
		cur := firstErr.Load()
		if cur <= target {
			return
		}
		if firstErr.CompareAndSwap(cur, target) {
			return
		}
	}
}

type readSmartBatch struct {
	opts           readSmartOptions
	prep           []readSmartPrepared
	allSmall       bool
	totalFullBytes int
	formattedIdx   int
	remaining      int
	out            strings.Builder
}

func newReadSmartBatch(n int, opts readSmartOptions) *readSmartBatch {
	return &readSmartBatch{
		opts:      opts,
		prep:      make([]readSmartPrepared, n),
		allSmall:  true,
		remaining: opts.MaxBytes,
	}
}

func (b *readSmartBatch) fitsFull() bool {
	return b.allSmall && b.totalFullBytes <= b.opts.MaxBytes
}

func (b *readSmartBatch) exhausted() bool {
	return !b.fitsFull() && b.remaining <= 0
}

func (b *readSmartBatch) prepare(idx int, entry readSmartEntry) {
	pe, fullBytes := prepareReadSmartEntry(entry, b.opts)
	if !pe.isSmall {
		b.allSmall = false
	}
	b.prep[idx] = pe
	b.totalFullBytes += fullBytes
}

func (b *readSmartBatch) prepareRange(entries []readSmartEntry, start, end int) {
	for i := start; i < end; i++ {
		entry := entries[i]
		entries[i] = readSmartEntry{}
		b.prepare(i, entry)
	}
}

func (b *readSmartBatch) flush(upto int) {
	if b.fitsFull() {
		return
	}
	n := len(b.prep)
	for b.formattedIdx < upto {
		p := b.prep[b.formattedIdx]
		if p.entry.Missing {
			b.remaining -= appendReadSmartSection(&b.out, p, 0, b.opts)
		} else {
			share := computeReadSmartShare(b.remaining, n, b.formattedIdx)
			b.remaining -= appendReadSmartSection(&b.out, p, share, b.opts)
		}
		b.prep[b.formattedIdx] = readSmartPrepared{}
		b.formattedIdx++
	}
}

func (b *readSmartBatch) finish() string {
	if b.fitsFull() {
		return formatReadSmartFull(b.prep, b.totalFullBytes)
	}
	return strings.TrimRight(b.out.String(), "\n")
}

func (s *sandbox) readSmartSequential(baseCtx context.Context, paths []string, opts readSmartOptions, shareHint int, batch *readSmartBatch) error {
	for i, p := range paths {
		if err := baseCtx.Err(); err != nil {
			return err
		}
		abs, rel, err := s.resolvePath(p)
		if err != nil {
			return err
		}
		var entry readSmartEntry
		if batch.exhausted() {
			entry, err = s.readSmartEntryMetadataOnly(abs, rel, opts)
		} else {
			entry, err = s.readSmartEntry(abs, rel, opts, shareHint)
		}
		if err != nil {
			return err
		}
		batch.prepare(i, entry)
		batch.flush(i + 1)
	}
	return nil
}

func (s *sandbox) readSmartWaveRange(
	baseCtx context.Context,
	paths []string,
	opts readSmartOptions,
	shareHint int,
	start, end int,
	metadataOnly bool,
	entries []readSmartEntry,
	errs []error,
	done []bool,
) error {
	waveLen := end - start
	if waveLen <= 0 {
		return nil
	}
	waveCtx, cancelWave := context.WithCancel(baseCtx)
	defer cancelWave()

	var firstErr atomic.Int64
	firstErr.Store(int64(end))

	runParallelWaves(waveCtx, waveLen, 0, func(_, offset int) int {
		idx := start + offset
		if waveCtx.Err() != nil || int64(idx) >= firstErr.Load() {
			return 0
		}
		var entry readSmartEntry
		abs, rel, err := s.resolvePath(paths[idx])
		if err == nil {
			if metadataOnly {
				entry, err = s.readSmartEntryMetadataOnly(abs, rel, opts)
			} else {
				entry, err = s.readSmartEntry(abs, rel, opts, shareHint)
				if err == nil {
					entry = prepareSmartEntryWithSymbols(entry, opts, shareHint)
				}
			}
		}
		if err != nil {
			errs[idx] = err
			done[idx] = true
			recordFirstErrIdx(&firstErr, idx)
			if idx == start {
				cancelWave()
			}
			return 0
		}
		entries[idx] = entry
		done[idx] = true
		return 1
	})

	for i := start; i < end; i++ {
		if errs[i] != nil {
			return errs[i]
		}
		if !done[i] {
			if err := baseCtx.Err(); err != nil {
				return err
			}
			return context.Canceled
		}
	}
	return nil
}

func (s *sandbox) readSmartParallelWaves(baseCtx context.Context, paths []string, opts readSmartOptions, shareHint int, batch *readSmartBatch) error {
	n := len(paths)
	entries := make([]readSmartEntry, n)
	errs := make([]error, n)
	done := make([]bool, n)

	workers := min(max(runtime.NumCPU(), 2), maxWaveWorkers, n)
	waveSize := workers
	maxWave := workers * 4

	for start := 0; start < n; {
		if batch.exhausted() {
			if err := s.readSmartWaveRange(baseCtx, paths, opts, shareHint, start, n, true, entries, errs, done); err != nil {
				return err
			}
			batch.prepareRange(entries, start, n)
			batch.flush(n)
			break
		}

		curWave := waveSize
		if !batch.fitsFull() {
			estFiles := max(batch.remaining/400+1, workers)
			curWave = min(curWave, estFiles)
		}
		end := min(start+curWave, n)
		if err := s.readSmartWaveRange(baseCtx, paths, opts, shareHint, start, end, false, entries, errs, done); err != nil {
			return err
		}
		batch.prepareRange(entries, start, end)
		batch.flush(end)

		start = end
		if waveSize < maxWave {
			waveSize = min(waveSize*2, maxWave)
		}
	}
	return nil
}

func (s *sandbox) readSmartFiles(paths []string, opts readSmartOptions) (string, error) {
	opts = normalizeReadSmartOptions(opts)
	n := len(paths)
	if n == 0 {
		return "", nil
	}
	baseCtx := s.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if err := baseCtx.Err(); err != nil {
		return "", err
	}

	shareHint := opts.MaxBytes
	if n > 1 {
		shareHint = min(max(opts.MaxBytes/n, 400), opts.MaxBytes)
	}

	batch := newReadSmartBatch(n, opts)
	var err error
	if n <= 4 {
		err = s.readSmartSequential(baseCtx, paths, opts, shareHint, batch)
	} else {
		err = s.readSmartParallelWaves(baseCtx, paths, opts, shareHint, batch)
	}
	if err != nil {
		return "", err
	}
	return batch.finish(), nil
}

const (
	readRangeBufSize      = 32 * 1024
	maxStatLineCountBytes = 2 * 1024 * 1024
)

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

type quotaContextReader struct {
	r      io.Reader
	ctx    context.Context
	ledger *execLedger
}

func (q *quotaContextReader) Read(p []byte) (int, error) {
	if q.ctx != nil {
		if err := q.ctx.Err(); err != nil {
			return 0, err
		}
	}
	n, err := q.r.Read(p)
	if n > 0 && q.ledger != nil {
		if qErr := q.ledger.recordReadBytes(int64(n)); qErr != nil {
			return 0, qErr
		}
	}
	return n, err
}

// extractLineRangeFromBytes slices 1-indexed lines [startLine, endLine] (or through EOF when !hasEnd)
// directly from data, splitting strictly on '\n' to match strings.Split(string(data), "\n").
func extractLineRangeFromBytes(data []byte, ctx context.Context, startLine, endLine int, hasEnd bool) ([]string, error) {
	if hasEnd && startLine > endLine {
		return nil, nil
	}
	var lines []string
	if hasEnd {
		lines = make([]string, 0, min(endLine-startLine+1, 256))
	}
	pos := 0
	lineNum := 1
	for {
		if ctx != nil && lineNum&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		idx := bytes.IndexByte(data[pos:], '\n')
		if idx < 0 {
			if lineNum >= startLine {
				lines = append(lines, string(data[pos:]))
			}
			return lines, nil
		}
		if lineNum >= startLine {
			lines = append(lines, string(data[pos:pos+idx]))
		}
		if hasEnd && lineNum == endLine {
			return lines, nil
		}
		pos += idx + 1
		lineNum++
	}
}

// streamLineRange reads 1-indexed lines [startLine, endLine] (or through EOF when !hasEnd)
// from r using bufio.Reader.ReadSlice('\n'), charging ledger incrementally per disk read and
// preserving exact strings.Split(text, "\n") semantics including CRLF and trailing newlines.
func streamLineRange(r io.Reader, ctx context.Context, ledger *execLedger, startLine, endLine int, hasEnd bool) ([]string, error) {
	if hasEnd && startLine > endLine {
		return nil, nil
	}
	qr := &quotaContextReader{r: r, ctx: ctx, ledger: ledger}
	br := bufio.NewReaderSize(qr, readRangeBufSize)

	var lines []string
	if hasEnd && endLine >= startLine {
		lines = make([]string, 0, min(endLine-startLine+1, 256))
	}

	var lineBuf []byte
	lineNum := 1
	for {
		if ctx != nil && lineNum&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}

		collecting := lineNum >= startLine
		lineBuf = lineBuf[:0]
		multiChunk := false

		for {
			frag, err := br.ReadSlice('\n')
			if err == bufio.ErrBufferFull {
				if collecting {
					lineBuf = append(lineBuf, frag...)
					multiChunk = true
				}
				continue
			}
			if err != nil && err != io.EOF {
				return nil, err
			}

			if err == nil && len(frag) > 0 && frag[len(frag)-1] == '\n' {
				frag = frag[:len(frag)-1]
			}

			if collecting {
				if multiChunk {
					lineBuf = append(lineBuf, frag...)
					lines = append(lines, string(lineBuf))
				} else {
					lines = append(lines, string(frag))
				}
			}

			if err == io.EOF {
				return lines, nil
			}
			if hasEnd && lineNum == endLine {
				return lines, nil
			}
			lineNum++
			break
		}
	}
}

func (s *sandbox) readFileLineRange(abs string, startLine, endLine int, hasEnd bool) ([]string, error) {
	if data, ok := s.staged[abs]; ok {
		return extractLineRangeFromBytes(data, s.ctx, startLine, endLine, hasEnd)
	}
	f, _, err := safepath.OpenRegularFileReadOnly(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if hasEnd && startLine > endLine {
		return nil, nil
	}
	return streamLineRange(f, s.ctx, s.ledger, startLine, endLine, hasEnd)
}

func readFileRange(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall, sig string, numbered bool) goja.Value {
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError(sig + " requires path"))
	}
	abs, _, err := sb.resolvePath(call.Arguments[0].String())
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if !numbered && (len(call.Arguments) == 1 || (goja.IsUndefined(call.Arguments[1]) && (len(call.Arguments) < 3 || goja.IsUndefined(call.Arguments[2])))) {
		data, err := sb.readFileBytes(abs)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return vm.ToValue(string(data))
	}
	startLine := 1
	if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Arguments[1]) {
		startLine = int(call.Arguments[1].ToInteger())
	}
	hasEnd := len(call.Arguments) >= 3 && !goja.IsUndefined(call.Arguments[2])
	endLine := 0
	if hasEnd {
		endLine = int(call.Arguments[2].ToInteger())
	}
	startLine = max(startLine, 1)
	lines, err := sb.readFileLineRange(abs, startLine, endLine, hasEnd)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if len(lines) == 0 {
		return vm.ToValue("")
	}
	if numbered {
		return vm.ToValue(formatNumberedLines(lines, startLine))
	}
	return vm.ToValue(strings.Join(lines, "\n"))
}
