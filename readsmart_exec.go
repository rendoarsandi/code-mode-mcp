package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"code-mode-mcp/internal/safepath"
)

const (
	readSmartMinWindowBytes = 4096
	readSmartMaxWindowBytes = 16384
	maxReadSmartPoolBytes   = 256 * 1024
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
	f, info, err := s.openRegularFileReadOnly(abs)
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

	var (
		bufPtr *[]byte
		dst    []byte
	)
	if !info.Mode().IsRegular() || info.Size() <= maxReadSmartPoolBytes {
		bufPtr = getReadSmartBuf()
		dst = *bufPtr
	}
	data, err := s.readOpenFileBoundedInto(f, info, dst, 0)
	if err != nil {
		putReadSmartBuf(bufPtr)
		return readSmartEntry{}, err
	}
	if bufPtr != nil {
		*bufPtr = data
	}
	return readSmartEntry{Rel: rel, Data: data, pooledBuf: bufPtr}, nil
}

func (s *sandbox) readSmartEntryMetadataOnly(abs, rel string, opts readSmartOptions) (readSmartEntry, error) {
	return s.readSmartEntryMetadataOnlyWithCache(abs, rel, opts, nil)
}

func (s *sandbox) readSmartEntryMetadataOnlyWithCache(abs, rel string, opts readSmartOptions, statCache *safepath.RegularFileStatCache) (readSmartEntry, error) {
	if data, ok := s.staged[abs]; ok {
		return readSmartEntry{Rel: rel, Bounded: true, ByteSize: int64(len(data))}, nil
	}
	var (
		size int64
		err  error
	)
	if statCache != nil {
		size, err = statCache.StatRegularFileSize(abs)
	} else {
		size, err = s.statRegularFileSize(abs)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && opts.Optional {
			return readSmartEntry{Rel: rel, Missing: true}, nil
		}
		return readSmartEntry{}, err
	}
	return readSmartEntry{Rel: rel, Bounded: true, ByteSize: size}, nil
}

func prepareSmartEntryWithSymbols(entry readSmartEntry, opts readSmartOptions, shareHint int) readSmartEntry {
	if !opts.Symbols || entry.Missing || entry.Bounded || !supportsSymbolExtraction(entry.Rel) {
		return entry
	}
	lineCount := bytes.Count(entry.Data, []byte{'\n'}) + 1
	if lineCount <= opts.MaxLines {
		hdrLen := readSmartFullHeaderLen(entry.Rel, lineCount, len(entry.Data))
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

	var statCache *safepath.RegularFileStatCache
	if metadataOnly {
		root := s.pinnedRoot
		var waveRoot *safepath.Root
		if root == nil {
			if realRoot, err := s.canonicalRoot(); err == nil {
				if opened, err := safepath.OpenRoot(realRoot); err == nil {
					root = opened
					waveRoot = opened
				}
			}
		}
		if root != nil {
			statCache = root.NewRegularFileStatCache()
			defer func() {
				_ = statCache.Close()
				if waveRoot != nil {
					_ = waveRoot.Close()
				}
			}()
		}
	}

	runParallelWaves(waveCtx, waveLen, 0, func(_, offset int) int {
		idx := start + offset
		if waveCtx.Err() != nil || int64(idx) >= firstErr.Load() {
			return 0
		}
		var entry readSmartEntry
		abs, rel, err := s.resolvePath(paths[idx])
		if err == nil {
			if metadataOnly {
				entry, err = s.readSmartEntryMetadataOnlyWithCache(abs, rel, opts, statCache)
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
