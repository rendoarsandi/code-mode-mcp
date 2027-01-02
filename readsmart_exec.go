package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"code-mode-mcp/internal/safepath"
)

const (
	readSmartMinWindowBytes     = 4096
	readSmartMaxWindowBytes     = 16384
	maxReadSmartPoolBytes       = 256 * 1024
	maxReadSmartSymbolFileBytes = maxReadSmartPoolBytes
)

var readSmartBufPool sync.Pool

func getReadSmartBuf() *[]byte {
	if p, ok := readSmartBufPool.Get().(*[]byte); ok {
		*p = (*p)[:0]
		return p
	}
	return new([]byte)
}

func putReadSmartBuf(p *[]byte) {
	if p == nil {
		return
	}
	b := *p
	if cap(b) == 0 || cap(b) > maxReadSmartPoolBytes {
		*p = nil
		return
	}
	*p = b[:0]
	readSmartBufPool.Put(p)
}

func borrowReadSmartSlice(n int) (*[]byte, []byte) {
	p := getReadSmartBuf()
	b := *p
	if cap(b) < n {
		b = make([]byte, n)
	} else {
		b = b[:n]
	}
	*p = b
	return p, b
}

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

func (s *sandbox) readSmartBoundedFromOpenFile(f io.ReadSeeker, rel string, fileSize int64, opts readSmartOptions, shareHint int) (readSmartEntry, error) {
	budget := shareHint
	if budget <= 0 || budget > opts.MaxBytes {
		budget = opts.MaxBytes
	}
	windowCap := int64(min(max(budget, readSmartMinWindowBytes), readSmartMaxWindowBytes))

	wantBoundedSymbols := opts.Symbols && supportsSymbolExtraction(rel)
	headCap := windowCap
	if wantBoundedSymbols && headCap < 32*1024 {
		headCap = 32 * 1024
	}
	if opts.HeadLines <= 0 && !wantBoundedSymbols {
		headCap = 0
	}
	headCap = min(headCap, fileSize)

	var (
		headBufPtr *[]byte
		headBuf    []byte
		tailBufPtr *[]byte
		tailBuf    []byte
	)
	defer func() {
		putReadSmartBuf(headBufPtr)
		putReadSmartBuf(tailBufPtr)
	}()

	if headCap > 0 {
		if headCap > s.remainingReadQuota() {
			return readSmartEntry{}, readQuotaExceededError()
		}
		headBufPtr, headBuf = borrowReadSmartSlice(int(headCap))
		headN, err := readAtMost(f, headBuf)
		if qErr := s.chargeReadQuota(int64(headN)); qErr != nil {
			return readSmartEntry{}, qErr
		}
		if err != nil {
			return readSmartEntry{}, err
		}
		headBuf = headBuf[:headN]
		*headBufPtr = headBuf
		if int64(headN) >= fileSize {
			owned := headBufPtr
			headBufPtr = nil
			return readSmartEntry{Rel: rel, Data: headBuf, pooledBuf: owned}, nil
		}
	}

	tailCap := windowCap
	if opts.TailLines <= 0 {
		tailCap = 0
	}
	if tailCap > 0 && int64(len(headBuf)) < fileSize {
		tailStart := fileSize - tailCap
		if tailStart <= int64(len(headBuf)) {
			// Tail window meets or overlaps headBuf; read the remaining bytes once to avoid double-reading.
			remBytes := fileSize - int64(len(headBuf))
			if remBytes > s.remainingReadQuota() {
				return readSmartEntry{}, readQuotaExceededError()
			}
			need := len(headBuf) + int(remBytes)
			if headBufPtr == nil {
				headBufPtr, headBuf = borrowReadSmartSlice(need)
				headBuf = headBuf[:0]
			} else if cap(headBuf) < need {
				grown := make([]byte, len(headBuf), need)
				copy(grown, headBuf)
				headBuf = grown
				*headBufPtr = headBuf
			}
			remDst := headBuf[len(headBuf):need]
			remN, err := readAtMost(f, remDst)
			if qErr := s.chargeReadQuota(int64(remN)); qErr != nil {
				return readSmartEntry{}, qErr
			}
			if err != nil {
				return readSmartEntry{}, err
			}
			full := headBuf[:len(headBuf)+remN]
			*headBufPtr = full
			owned := headBufPtr
			headBufPtr = nil
			return readSmartEntry{Rel: rel, Data: full, pooledBuf: owned}, nil
		}

		if tailCap > s.remainingReadQuota() {
			return readSmartEntry{}, readQuotaExceededError()
		}
		if _, err := f.Seek(tailStart, io.SeekStart); err != nil {
			return readSmartEntry{}, err
		}
		tailBufPtr, tailBuf = borrowReadSmartSlice(int(tailCap))
		tailN, err := readAtMost(f, tailBuf)
		if qErr := s.chargeReadQuota(int64(tailN)); qErr != nil {
			return readSmartEntry{}, qErr
		}
		if err != nil {
			return readSmartEntry{}, err
		}
		tailBuf = tailBuf[:tailN]
		*tailBufPtr = tailBuf
	}

	headBytes, headCount := trimBoundedHeadBytes(headBuf, opts.HeadLines, int64(len(headBuf)) < fileSize)
	tailBytes, tailCount := trimBoundedTailBytes(tailBuf, true, opts.TailLines)

	var (
		syms       []symbolInfo
		symPtr     *[]symbolInfo
		symsReady  bool
	)
	if wantBoundedSymbols && len(headBuf) > 0 {
		symSlice := headBuf
		if int64(len(headBuf)) < fileSize {
			if lastNL := bytes.LastIndexByte(headBuf, '\n'); lastNL > 0 {
				symSlice = headBuf[:lastNL]
			}
		}
		symPtr = getSymbolScratch()
		syms = extractSymbolsFromBytesInto(rel, symSlice, *symPtr)
		*symPtr = syms
		symsReady = true
	}

	entry := readSmartEntry{
		Rel:          rel,
		Bounded:      true,
		ByteSize:     fileSize,
		HeadBytes:    headBytes,
		HeadCount:    headCount,
		TailBytes:    tailBytes,
		TailCount:    tailCount,
		Symbols:      syms,
		pooledSyms:   symPtr,
		SymbolsReady: symsReady,
	}
	if (headCount > 0 || len(syms) > 0) && headBufPtr != nil {
		entry.pooledBuf = headBufPtr
		headBufPtr = nil
	}
	if tailCount > 0 && tailBufPtr != nil {
		entry.pooledTailBuf = tailBufPtr
		tailBufPtr = nil
	}
	return entry, nil
}

func (s *sandbox) readSmartEntry(abs, rel string, opts readSmartOptions, shareHint int) (readSmartEntry, error) {
	if data, ok := s.staged[abs]; ok {
		return readSmartEntry{Rel: rel, Data: data}, nil
	}
	var rf safepath.RegularFile
	if err := s.openRegularFileRawInto(abs, &rf); err != nil {
		if errors.Is(err, os.ErrNotExist) && opts.Optional {
			return readSmartEntry{Rel: rel, Missing: true}, nil
		}
		return readSmartEntry{}, err
	}
	defer rf.Close()

	size := rf.Size()
	symbolFileCap := max(int64(opts.MaxBytes), int64(maxReadSmartSymbolFileBytes))
	needsSymbols := opts.Symbols && supportsSymbolExtraction(rel) && size <= symbolFileCap
	if !needsSymbols && size > int64(opts.MaxBytes) {
		return s.readSmartBoundedFromOpenFile(&rf, rel, size, opts, shareHint)
	}

	var (
		bufPtr *[]byte
		dst    []byte
	)
	if size <= maxReadSmartPoolBytes {
		bufPtr = getReadSmartBuf()
		dst = *bufPtr
	}
	readLimit := symbolFileCap
	data, _, truncated, err := s.readRegularFileBoundedInto(&rf, size, dst, readLimit, false, true, true)
	if err != nil {
		putReadSmartBuf(bufPtr)
		return readSmartEntry{}, err
	}
	if truncated {
		putReadSmartBuf(bufPtr)
		return s.readSmartBoundedFromOpenFile(&rf, rel, size, opts, shareHint)
	}
	if bufPtr != nil {
		*bufPtr = data
	}
	return readSmartEntry{Rel: rel, Data: data, pooledBuf: bufPtr}, nil
}

func (s *sandbox) readSmartEntryMetadataOnly(abs, rel string, opts readSmartOptions) (readSmartEntry, error) {
	if data, ok := s.staged[abs]; ok {
		return readSmartEntry{Rel: rel, Bounded: true, ByteSize: int64(len(data))}, nil
	}
	var rf safepath.RegularFile
	if err := s.openRegularFileRawInto(abs, &rf); err != nil {
		if errors.Is(err, os.ErrNotExist) && opts.Optional {
			return readSmartEntry{Rel: rel, Missing: true}, nil
		}
		return readSmartEntry{}, err
	}
	size := rf.Size()
	_ = rf.Close()
	return readSmartEntry{Rel: rel, Bounded: true, ByteSize: size}, nil
}

func prepareSmartEntryWithSymbols(entry readSmartEntry, opts readSmartOptions, shareHint int) readSmartEntry {
	if !opts.Symbols || entry.Missing || entry.Bounded || !supportsSymbolExtraction(entry.Rel) {
		return entry
	}
	lineCount := bytes.Count(entry.Data, []byte{'\n'}) + 1
	entry.LineCount = lineCount
	if lineCount <= opts.MaxLines {
		hdrLen := readSmartFullHeaderLen(entry.Rel, lineCount, len(entry.Data))
		fullBytes := hdrLen + numberedLinesByteLen(len(entry.Data), lineCount) + 1
		if fullBytes <= shareHint {
			return entry
		}
	}
	symPtr := getSymbolScratch()
	syms := extractSymbolsFromBytesInto(entry.Rel, entry.Data, *symPtr)
	*symPtr = syms
	entry.Symbols = syms
	entry.pooledSyms = symPtr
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
	if b.out.Cap() == 0 && b.opts.MaxBytes > 0 {
		b.out.Grow(min(b.opts.MaxBytes, 64*1024) + min(len(b.prep)*96, 16*1024))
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
		b.prep[b.formattedIdx].entry.release()
		b.prep[b.formattedIdx] = readSmartPrepared{}
		b.formattedIdx++
	}
}

func (b *readSmartBatch) releaseAll() {
	for i := range b.prep {
		b.prep[i].entry.release()
		b.prep[i] = readSmartPrepared{}
	}
}

func (b *readSmartBatch) finish() string {
	if b.fitsFull() {
		out := formatReadSmartFull(b.prep, b.totalFullBytes)
		b.releaseAll()
		return out
	}
	b.releaseAll()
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
	defer func() {
		for i := range entries {
			entries[i].release()
		}
	}()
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
	defer batch.releaseAll()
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
