package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"code-mode-mcp/internal/safepath"
	"github.com/dop251/goja"
)

const (
	defaultZipMaxEntries   = 500
	maxZipMaxEntries       = 5000
	defaultZipMaxReadBytes = 4 * 1024 * 1024
	maxZipReadBytesLimit   = 16 * 1024 * 1024
	maxCachedZipArchives   = 8
	maxZipVerifyDirBytes   = 2 * 1024 * 1024
)

type zipEntryInfo struct {
	Name           string `json:"name"`
	Size           uint64 `json:"size"`
	CompressedSize uint64 `json:"compressedSize"`
	IsDir          bool   `json:"isDir"`
}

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
	name                string
	headerSkippedBefore int
}

func zipCtxErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func openZipReader(abs string) (*zip.Reader, *os.File, os.FileInfo, error) {
	f, info, err := safepath.OpenRegularFileReadOnly(abs)
	if err != nil {
		return nil, nil, nil, err
	}
	zr, err := zip.NewReader(f, info.Size())
	if err != nil {
		_ = f.Close()
		return nil, nil, nil, err
	}
	return zr, f, info, nil
}

type cachedZipArchive struct {
	abs          string
	reader       *zip.Reader
	file         *os.File
	size         int64
	modTime      time.Time
	info         os.FileInfo
	cdOffset     int64
	cdSize       int64
	eocdOffset   int64
	cdCRC        uint32
	cdVerifiable bool

	indexed    bool
	hasNonNorm bool
	exact      map[string]*zip.File
	norm       map[string]*zip.File
}

func findZipEOCDInSlice(buf []byte, bufStart int64) (cdOffset, cdSize, eocdOffset int64, ok bool) {
	const minEOCDLen = 22
	for i := len(buf) - minEOCDLen; i >= 0; i-- {
		if buf[i] != 0x50 || buf[i+1] != 0x4b || buf[i+2] != 0x05 || buf[i+3] != 0x06 {
			continue
		}
		commentLen := int(binary.LittleEndian.Uint16(buf[i+20 : i+22]))
		if i+minEOCDLen+commentLen != len(buf) {
			continue
		}
		eocdOffset = bufStart + int64(i)
		cdSize = int64(binary.LittleEndian.Uint32(buf[i+12 : i+16]))
		cdOffset = int64(binary.LittleEndian.Uint32(buf[i+16 : i+20]))
		return cdOffset, cdSize, eocdOffset, true
	}
	return 0, 0, 0, false
}

func findZipEOCD(f *os.File, size int64) (cdOffset, cdSize, eocdOffset int64, ok bool) {
	const (
		minEOCDLen       = 22
		maxEOCDSearchLen = 65535 + minEOCDLen
		fastTailLen      = 1024
		zip64LocatorLen  = 20
		zip64EOCDLen     = 56
		uint32Max        = 0xffffffff
	)
	if f == nil || size < minEOCDLen {
		return 0, 0, 0, false
	}

	var tailBuf [fastTailLen]byte
	tailLen := int(min(size, int64(fastTailLen)))
	tailStart := size - int64(tailLen)
	if n, err := f.ReadAt(tailBuf[:tailLen], tailStart); err != nil || n != tailLen {
		return 0, 0, 0, false
	}
	cdOffset, cdSize, eocdOffset, ok = findZipEOCDInSlice(tailBuf[:tailLen], tailStart)
	if !ok && size > int64(fastTailLen) {
		searchLen := int(min(size, int64(maxEOCDSearchLen)))
		searchStart := size - int64(searchLen)
		searchBuf := make([]byte, searchLen)
		if n, err := f.ReadAt(searchBuf, searchStart); err != nil || n != searchLen {
			return 0, 0, 0, false
		}
		cdOffset, cdSize, eocdOffset, ok = findZipEOCDInSlice(searchBuf, searchStart)
	}
	if !ok {
		return 0, 0, 0, false
	}

	if cdSize == uint32Max || cdOffset == uint32Max {
		if eocdOffset < zip64LocatorLen {
			return 0, 0, 0, false
		}
		var loc [zip64LocatorLen]byte
		if n, err := f.ReadAt(loc[:], eocdOffset-zip64LocatorLen); err != nil || n != zip64LocatorLen {
			return 0, 0, 0, false
		}
		if loc[0] != 0x50 || loc[1] != 0x4b || loc[2] != 0x06 || loc[3] != 0x07 {
			return 0, 0, 0, false
		}
		z64OffU := binary.LittleEndian.Uint64(loc[8:16])
		if z64OffU > uint64(eocdOffset-zip64LocatorLen) {
			return 0, 0, 0, false
		}
		z64Off := int64(z64OffU)
		if z64Off+zip64EOCDLen > eocdOffset-zip64LocatorLen {
			return 0, 0, 0, false
		}
		var z64 [zip64EOCDLen]byte
		if n, err := f.ReadAt(z64[:], z64Off); err != nil || n != zip64EOCDLen {
			return 0, 0, 0, false
		}
		if z64[0] != 0x50 || z64[1] != 0x4b || z64[2] != 0x06 || z64[3] != 0x06 {
			return 0, 0, 0, false
		}
		cdSizeU := binary.LittleEndian.Uint64(z64[40:48])
		cdOffU := binary.LittleEndian.Uint64(z64[48:56])
		if cdSizeU > uint64(size) || cdOffU > uint64(size) {
			return 0, 0, 0, false
		}
		cdSize = int64(cdSizeU)
		cdOffset = int64(cdOffU)
	}

	if cdOffset < 0 || cdSize < 0 || cdOffset > eocdOffset || cdOffset+cdSize > eocdOffset || eocdOffset >= size {
		return 0, 0, 0, false
	}
	return cdOffset, cdSize, eocdOffset, true
}

var zipVerifyBufPool = sync.Pool{
	New: func() any {
		return new([8192]byte)
	},
}

func crc32FileRange(f *os.File, offset, length int64) (uint32, bool) {
	if f == nil || offset < 0 || length < 0 {
		return 0, false
	}
	bufPtr := zipVerifyBufPool.Get().(*[8192]byte)
	defer zipVerifyBufPool.Put(bufPtr)
	buf := bufPtr[:]
	var crc uint32
	off := offset
	remaining := length
	for remaining > 0 {
		chunk := int(min(remaining, int64(len(buf))))
		n, err := f.ReadAt(buf[:chunk], off)
		if err != nil || n != chunk {
			return 0, false
		}
		crc = crc32.Update(crc, crc32.IEEETable, buf[:n])
		off += int64(n)
		remaining -= int64(n)
	}
	return crc, true
}

func computeZipDirFingerprint(f *os.File, size int64) (cdOffset, cdSize, eocdOffset int64, crc uint32, ok bool) {
	cdOffset, cdSize, eocdOffset, ok = findZipEOCD(f, size)
	if !ok {
		return 0, 0, 0, 0, false
	}
	tailLen := size - cdOffset
	if tailLen < 0 || tailLen > maxZipVerifyDirBytes || cdSize > maxZipVerifyDirBytes {
		return cdOffset, cdSize, eocdOffset, 0, false
	}
	crc, ok = crc32FileRange(f, cdOffset, tailLen)
	if !ok {
		return 0, 0, 0, 0, false
	}
	return cdOffset, cdSize, eocdOffset, crc, true
}

func normalizeZipEntryName(name string) string {
	return filepath.ToSlash(strings.TrimPrefix(strings.TrimPrefix(name, "./"), "/"))
}

func (c *cachedZipArchive) ensureIndex() {
	if c.indexed {
		return
	}
	n := len(c.reader.File)
	c.exact = make(map[string]*zip.File, n)
	for _, f := range c.reader.File {
		if _, exists := c.exact[f.Name]; !exists {
			c.exact[f.Name] = f
		}
		if !c.hasNonNorm && normalizeZipEntryName(f.Name) != f.Name {
			c.hasNonNorm = true
		}
	}
	c.indexed = true
}

func (c *cachedZipArchive) ensureNormIndex() {
	c.norm = make(map[string]*zip.File, len(c.reader.File))
	for _, f := range c.reader.File {
		fn := normalizeZipEntryName(f.Name)
		if _, exists := c.norm[fn]; !exists {
			c.norm[fn] = f
		}
	}
}

func (c *cachedZipArchive) findEntry(entry string) *zip.File {
	c.ensureIndex()
	if f, ok := c.exact[entry]; ok {
		return f
	}
	q := normalizeZipEntryName(entry)
	if !c.hasNonNorm {
		if q == entry {
			return nil
		}
		return c.exact[q]
	}
	if c.norm == nil {
		c.ensureNormIndex()
	}
	return c.norm[q]
}

type zipArchiveCache struct {
	maxOpen int
	entries []*cachedZipArchive // ordered LRU (index 0) -> MRU (last index)
}

func newZipArchiveCache(maxOpen int) *zipArchiveCache {
	if maxOpen <= 0 {
		maxOpen = maxCachedZipArchives
	}
	return &zipArchiveCache{
		maxOpen: maxOpen,
		entries: make([]*cachedZipArchive, 0, maxOpen),
	}
}

func (c *zipArchiveCache) indexOf(abs string) int {
	for i, e := range c.entries {
		if e.abs == abs {
			return i
		}
	}
	return -1
}

func (c *zipArchiveCache) promoteToMRU(idx int) *cachedZipArchive {
	e := c.entries[idx]
	last := len(c.entries) - 1
	if idx != last {
		copy(c.entries[idx:], c.entries[idx+1:])
		c.entries[last] = e
	}
	return e
}

func (c *zipArchiveCache) removeAt(idx int) {
	e := c.entries[idx]
	if e.file != nil {
		_ = e.file.Close()
		e.file = nil
	}
	copy(c.entries[idx:], c.entries[idx+1:])
	c.entries[len(c.entries)-1] = nil
	c.entries = c.entries[:len(c.entries)-1]
}

func (c *zipArchiveCache) get(abs string, verifyDisk bool) (*cachedZipArchive, error) {
	if idx := c.indexOf(abs); idx >= 0 {
		e := c.entries[idx]
		if verifyDisk {
			info, err := os.Lstat(abs)
			fresh := err == nil &&
				info.Mode().IsRegular() &&
				os.SameFile(e.info, info) &&
				info.Size() == e.size &&
				info.ModTime().Equal(e.modTime) &&
				e.cdVerifiable
			if fresh {
				crc, ok := crc32FileRange(e.file, e.cdOffset, e.size-e.cdOffset)
				fresh = ok && crc == e.cdCRC
			}
			if !fresh {
				c.removeAt(idx)
			} else {
				return c.promoteToMRU(idx), nil
			}
		} else {
			return c.promoteToMRU(idx), nil
		}
	}

	if len(c.entries) >= c.maxOpen {
		c.removeAt(0)
	}

	zr, f, info, err := openZipReader(abs)
	if err != nil {
		return nil, err
	}
	cdOffset, cdSize, eocdOffset, cdCRC, cdVerifiable := computeZipDirFingerprint(f, info.Size())
	entry := &cachedZipArchive{
		abs:          abs,
		reader:       zr,
		file:         f,
		size:         info.Size(),
		modTime:      info.ModTime(),
		info:         info,
		cdOffset:     cdOffset,
		cdSize:       cdSize,
		eocdOffset:   eocdOffset,
		cdCRC:        cdCRC,
		cdVerifiable: cdVerifiable,
	}
	c.entries = append(c.entries, entry)
	return entry, nil
}

func (c *zipArchiveCache) invalidatePath(abs string) {
	if idx := c.indexOf(abs); idx >= 0 {
		c.removeAt(idx)
	}
}

func (c *zipArchiveCache) closeAll() {
	for i, e := range c.entries {
		if e != nil && e.file != nil {
			_ = e.file.Close()
			e.file = nil
		}
		c.entries[i] = nil
	}
	c.entries = c.entries[:0]
}

func (s *sandbox) getZipArchive(abs string) (*cachedZipArchive, error) {
	if s.zipCache == nil {
		s.zipCache = newZipArchiveCache(maxCachedZipArchives)
		if s.session != nil {
			s.session.zipCache = s.zipCache
		}
	}
	verifyDisk := !s.readOnly || !s.zipVerified[abs]
	za, err := s.zipCache.get(abs, verifyDisk)
	if err != nil {
		return nil, err
	}
	if s.readOnly && !s.zipVerified[abs] {
		if s.zipVerified == nil {
			s.zipVerified = make(map[string]bool)
		}
		s.zipVerified[abs] = true
	}
	return za, nil
}

func (s *sandbox) invalidateZipCachePath(abs string) {
	delete(s.zipVerified, abs)
	if s.zipCache != nil {
		s.zipCache.invalidatePath(abs)
	}
}

func (s *sandbox) closeZipCache() {
	clear(s.zipVerified)
	if s.zipCache != nil {
		s.zipCache.closeAll()
	}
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

func readZipLineRange(f *zip.File, ctx context.Context, ledger *execLedger, maxBytes, startLine, endLine int, hasEnd bool) ([]string, bool, error) {
	if hasEnd && startLine > endLine {
		return nil, false, nil
	}
	maxBytes = max(maxBytes, 0)
	rc, err := f.Open()
	if err != nil {
		return nil, false, err
	}
	defer rc.Close()

	limited := &zipMaxBytesReader{r: rc, remaining: int64(maxBytes)}
	lines, err := streamLineRange(limited, ctx, ledger, startLine, endLine, hasEnd)
	if err != nil {
		if errors.Is(err, errZipEntryExceedsMaxBytes) {
			return nil, true, nil
		}
		return nil, false, err
	}
	if limited.exceeded {
		return nil, true, nil
	}
	return lines, false, nil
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
	for _, f := range zr.File {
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
		if ignoreGlobs.matchNormalized(matchName) {
			continue
		}
		if !includeGlob.matchNormalized(matchName) {
			continue
		}
		if f.UncompressedSize64 > uint64(defaultZipMaxReadBytes) {
			pendingHeaderSkipped++
			continue
		}
		candidates = append(candidates, zipGrepCandidate{
			file:                f,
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
	candidates, entryCapTruncated, trailingHeaderSkipped, err := collectZipGrepCandidates(ctx, zr, includeGlob, ignoreGlobs)
	if err != nil {
		return nil, false, 0, 0, err
	}

	n := len(candidates)
	if n == 0 {
		return []zipGrepHit{}, entryCapTruncated, trailingHeaderSkipped, 0, nil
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
		data, bytesRead, isBinary, exceeded, err := readZipFileForGrepInto(cand.file, scratch, readLimit, !includeBinary)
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

func readZipFileForGrepInto(f *zip.File, dst []byte, maxBytes int, stopOnNul bool) ([]byte, int64, bool, bool, error) {
	buf := dst[:0]
	rc, err := f.Open()
	if err != nil {
		return buf, 0, false, false, err
	}
	defer rc.Close()

	var sizeHint int64
	if f.UncompressedSize64 > 0 {
		const maxSizeHint = uint64(1<<63 - 1)
		sizeHint = int64(min(f.UncompressedSize64, maxSizeHint))
	}
	return readStreamForScanInto(rc, buf, int64(maxBytes), sizeHint, stopOnNul)
}

type zipReadOpts struct {
	startLine    int
	endLine      int
	hasLineSlice bool
	maxBytes     int
	encoding     string
}

func parseZipReadOpts(vm *goja.Runtime, args []goja.Value, sig string) zipReadOpts {
	opts := zipReadOpts{
		maxBytes: defaultZipMaxReadBytes,
		encoding: "utf8",
	}

	if len(args) >= 3 && !goja.IsUndefined(args[2]) && !goja.IsNull(args[2]) {
		arg2 := args[2]
		if obj, ok := arg2.(*goja.Object); ok && obj.ClassName() != "RegExp" {
			o := jsOpts{obj}
			if n, ok := o.optInt("startLine"); ok {
				opts.startLine = n
				opts.hasLineSlice = true
			}
			if n, ok := o.optInt("endLine"); ok {
				opts.endLine = n
				opts.hasLineSlice = true
			}
			if n, ok := o.optPosInt("maxBytes"); ok {
				opts.maxBytes = n
			}
			if s, ok := o.optString("encoding"); ok {
				enc := strings.ToLower(strings.TrimSpace(s))
				if enc == "base64" || enc == "hex" || enc == "utf8" || enc == "utf-8" {
					opts.encoding = enc
				} else {
					panic(vm.NewTypeError(fmt.Sprintf("%s: unsupported encoding %q (use utf8, base64, or hex)", sig, enc)))
				}
			}
		} else {
			opts.startLine = int(arg2.ToInteger())
			opts.hasLineSlice = true
		}
	}
	if len(args) >= 4 && !goja.IsUndefined(args[3]) && !goja.IsNull(args[3]) {
		opts.endLine = int(args[3].ToInteger())
		opts.hasLineSlice = true
	}
	opts.maxBytes = min(opts.maxBytes, maxZipReadBytesLimit)
	return opts
}

func buildZipAPI(vm *goja.Runtime, getSB func() *sandbox) map[string]any {
	return map[string]any{
		"list": func(call goja.FunctionCall) goja.Value {
			return zipList(vm, getSB(), call)
		},
		"read": func(call goja.FunctionCall) goja.Value {
			return zipRead(vm, getSB(), call)
		},
		"grep": func(call goja.FunctionCall) goja.Value {
			return zipGrep(vm, getSB(), call)
		},
	}
}

func zipList(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "zip.list(path, globOrOpts?)"
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError(sig + " requires archive path"))
	}
	abs, rel, err := sb.resolvePath(call.Arguments[0].String())
	if err != nil {
		panic(vm.NewGoError(err))
	}

	opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments, sig, defaultZipMaxEntries, "maxEntries", "max")
	opts.maxCount = min(opts.maxCount, maxZipMaxEntries)

	za, err := sb.getZipArchive(abs)
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("zip.list: failed to open %s: %w", rel, err)))
	}
	zr := za.reader

	includeGlob := compileGlob(opts.globPat)
	ignoreGlobs := compileGlobSet(opts.ignore)
	entries := make([]zipEntryInfo, 0, min(len(zr.File), opts.maxCount))
	truncated := false
	for _, f := range zr.File {
		if sb.ctx.Err() != nil {
			panic(vm.NewGoError(sb.ctx.Err()))
		}
		name := filepath.ToSlash(f.Name)
		matchName := strings.TrimPrefix(name, "./")
		if ignoreGlobs.matchNormalized(matchName) {
			continue
		}
		if !includeGlob.matchNormalized(matchName) {
			continue
		}
		if len(entries) >= opts.maxCount {
			truncated = true
			break
		}
		entries = append(entries, zipEntryInfo{
			Name:           name,
			Size:           f.UncompressedSize64,
			CompressedSize: f.CompressedSize64,
			IsDir:          f.FileInfo().IsDir(),
		})
	}
	return toJSArrayWithProps(vm, entries, map[string]any{
		"truncated":    truncated,
		"totalEntries": len(zr.File),
	})
}

func zipRead(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "zip.read(path, entry, startLineOrOpts?, endLine?)"
	if len(call.Arguments) < 2 {
		panic(vm.NewTypeError(sig + " requires archive path and entry name"))
	}
	abs, rel, err := sb.resolvePath(call.Arguments[0].String())
	if err != nil {
		panic(vm.NewGoError(err))
	}
	entryName := strings.TrimSpace(call.Arguments[1].String())
	if entryName == "" {
		panic(vm.NewTypeError(sig + ": entry name cannot be empty"))
	}

	opts := parseZipReadOpts(vm, call.Arguments, sig)

	za, err := sb.getZipArchive(abs)
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("zip.read: failed to open %s: %w", rel, err)))
	}

	target := za.findEntry(entryName)
	if target == nil {
		panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q not found in %s", entryName, rel)))
	}
	if target.FileInfo().IsDir() {
		panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q in %s is a directory", entryName, rel)))
	}
	if target.UncompressedSize64 > uint64(opts.maxBytes) {
		panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q in %s is %d bytes, exceeds limit %d (pass { maxBytes } up to %d)", entryName, rel, target.UncompressedSize64, opts.maxBytes, maxZipReadBytesLimit)))
	}

	if opts.hasLineSlice && (opts.encoding == "utf8" || opts.encoding == "utf-8") {
		startLine := max(opts.startLine, 1)
		hasEnd := opts.endLine > 0
		if hasEnd && startLine > opts.endLine {
			return vm.ToValue("")
		}
		lines, exceeded, err := readZipLineRange(target, sb.ctx, sb.ledger, opts.maxBytes, startLine, opts.endLine, hasEnd)
		if err != nil {
			if strings.Contains(err.Error(), "file read byte quota exceeded") {
				panic(vm.NewGoError(err))
			}
			panic(vm.NewGoError(fmt.Errorf("zip.read: failed to read %q from %s: %w", entryName, rel, err)))
		}
		if exceeded {
			panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q in %s exceeds %d byte limit (pass { maxBytes } up to %d)", entryName, rel, opts.maxBytes, maxZipReadBytesLimit)))
		}
		return vm.ToValue(strings.Join(lines, "\n"))
	}

	readLimit := opts.maxBytes
	if sb.ledger != nil {
		if rem := sb.ledger.remainingReadBytes(); rem < int64(readLimit) {
			readLimit = int(rem)
		}
	}

	data, bytesRead, exceeded, err := readZipFileLimited(target, readLimit)
	if sb.ledger != nil && bytesRead > 0 {
		if qErr := sb.ledger.recordReadBytes(bytesRead); qErr != nil {
			panic(vm.NewGoError(qErr))
		}
	}
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("zip.read: failed to read %q from %s: %w", entryName, rel, err)))
	}
	if exceeded {
		panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q in %s exceeds %d byte limit (pass { maxBytes } up to %d)", entryName, rel, opts.maxBytes, maxZipReadBytesLimit)))
	}

	switch opts.encoding {
	case "base64":
		return vm.ToValue(base64.StdEncoding.EncodeToString(data))
	case "hex":
		return vm.ToValue(hex.EncodeToString(data))
	}

	return vm.ToValue(string(data))
}

func zipGrep(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "zip.grep(path, pattern, globOrOpts?, optsOrMaxHits?)"
	if len(call.Arguments) < 2 {
		panic(vm.NewTypeError(sig + " requires archive path and regex/string pattern"))
	}
	abs, rel, err := sb.resolvePath(call.Arguments[0].String())
	if err != nil {
		panic(vm.NewGoError(err))
	}
	_, re := parseRegexArg(vm, call.Arguments[1], sig)

	// Shift arguments by 1 so parseSearchCallOpts parses globOrOpts and optsOrMaxHits cleanly.
	opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments[1:], sig, 200, "maxHits", "max")
	includeBinary := false
	for _, argIdx := range []int{2, 3} {
		if len(call.Arguments) > argIdx && !goja.IsUndefined(call.Arguments[argIdx]) && !goja.IsNull(call.Arguments[argIdx]) {
			if obj, ok := call.Arguments[argIdx].(*goja.Object); ok && obj.ClassName() != "RegExp" {
				if b, ok := (jsOpts{obj}).optBool("includeBinary"); ok {
					includeBinary = b
				}
			}
		}
	}

	za, err := sb.getZipArchive(abs)
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("zip.grep: failed to open %s: %w", rel, err)))
	}
	zr := za.reader

	includeGlob := compileGlob(opts.globPat)
	ignoreGlobs := compileGlobSet(opts.ignore)
	hits, truncated, skippedLarge, skippedBinary, err := grepZipArchive(sb.ctx, sb.ledger, zr, re, includeGlob, ignoreGlobs, opts.maxCount, includeBinary)
	if err != nil {
		panic(vm.NewGoError(err))
	}

	props := map[string]any{"truncated": truncated}
	if skippedLarge > 0 {
		props["skippedLargeEntries"] = skippedLarge
	}
	if skippedBinary > 0 {
		props["skippedBinaryEntries"] = skippedBinary
	}
	return toJSArrayWithProps(vm, hits, props)
}
