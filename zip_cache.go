package main

import (
	"archive/zip"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"code-mode-mcp/internal/safepath"
)

const (
	maxCachedZipArchives    = 8
	maxZipCentralDirBytes   = 8 * 1024 * 1024
	maxZipCentralDirEntries = 50_000
	maxZipInitOverheadBytes = 128 * 1024
	maxZipEOCDSearchLen     = 65535 + 22
	maxZipVerifyDirBytes    = maxZipCentralDirBytes + maxZipInitOverheadBytes + maxZipEOCDSearchLen
	maxCachedZipDirBytes    = 16 * 1024 * 1024
)

type readerAtBox struct {
	r io.ReaderAt
}

type boundedZipInitReader struct {
	r              atomic.Pointer[readerAtBox]
	active         atomic.Bool
	maxCDBytes     int64
	maxQuota       int64
	totalBytesRead int64
	diskBytesRead  int64
	tailStart      int64
	tailBuf        []byte
	limitErr       error
}

func newBoundedZipInitReader(r io.ReaderAt, maxCDBytes, maxQuota, tailStart int64, tailBuf []byte) *boundedZipInitReader {
	br := &boundedZipInitReader{
		maxCDBytes: maxCDBytes,
		maxQuota:   maxQuota,
		tailStart:  tailStart,
		tailBuf:    tailBuf,
	}
	if r != nil {
		br.r.Store(&readerAtBox{r: r})
	}
	br.active.Store(true)
	return br
}

func (b *boundedZipInitReader) disable() {
	b.active.Store(false)
	b.tailBuf = nil
}

func (b *boundedZipInitReader) detach() {
	if b == nil {
		return
	}
	b.active.Store(false)
	b.tailBuf = nil
	b.r.Store(nil)
}

func (b *boundedZipInitReader) ReadAt(p []byte, off int64) (int, error) {
	if !b.active.Load() {
		box := b.r.Load()
		if box == nil || box.r == nil {
			return 0, os.ErrClosed
		}
		return box.r.ReadAt(p, off)
	}
	if b.limitErr != nil {
		return 0, b.limitErr
	}
	remCD := b.maxCDBytes - b.totalBytesRead
	if remCD < 0 {
		remCD = 0
	}
	if b.tailBuf != nil && off >= b.tailStart {
		tailEnd := b.tailStart + int64(len(b.tailBuf))
		if off >= tailEnd {
			return 0, io.EOF
		}
		avail := tailEnd - off
		toCopy := min(int64(len(p)), avail)
		if toCopy > remCD {
			b.totalBytesRead += remCD + 1
			b.limitErr = fmt.Errorf("zip central directory size (%d bytes read) exceeds limit (%d bytes)", b.totalBytesRead, maxZipCentralDirBytes)
			return 0, b.limitErr
		}
		n := copy(p[:toCopy], b.tailBuf[off-b.tailStart:])
		b.totalBytesRead += int64(n)
		if int64(n) < int64(len(p)) {
			return n, io.EOF
		}
		return n, nil
	}
	remQuota := b.maxQuota - b.diskBytesRead
	if remQuota < 0 {
		remQuota = 0
	}
	rem := min(remCD, remQuota)
	readBuf := p
	if int64(len(readBuf)) > rem+1 {
		readBuf = readBuf[:rem+1]
	}
	box := b.r.Load()
	if box == nil || box.r == nil {
		return 0, os.ErrClosed
	}
	n, err := box.r.ReadAt(readBuf, off)
	if n > 0 {
		b.totalBytesRead += int64(n)
		b.diskBytesRead += int64(n)
		if b.totalBytesRead > b.maxCDBytes {
			b.limitErr = fmt.Errorf("zip central directory size (%d bytes read) exceeds limit (%d bytes)", b.totalBytesRead, maxZipCentralDirBytes)
			return 0, b.limitErr
		}
		if b.diskBytesRead > b.maxQuota {
			b.limitErr = readQuotaExceededError()
			return 0, b.limitErr
		}
	}
	return n, err
}

func openZipReader(abs string, ledger *execLedger) (*zip.Reader, *os.File, os.FileInfo, int64, int64, error) {
	zr, _, f, info, cdOffset, accountedBytes, _, _, err := openZipReaderWith(abs, ledger, safepath.OpenRegularFileReadOnly)
	return zr, f, info, cdOffset, accountedBytes, err
}

func openZipReaderWith(abs string, ledger *execLedger, openFn func(string) (*os.File, os.FileInfo, error)) (*zip.Reader, *boundedZipInitReader, *os.File, os.FileInfo, int64, int64, uint32, bool, error) {
	f, info, err := openFn(abs)
	if err != nil {
		return nil, nil, nil, nil, 0, 0, 0, false, err
	}
	return openZipReaderFromFile(f, info, ledger)
}

func openZipReaderFromFile(f *os.File, info os.FileInfo, ledger *execLedger) (*zip.Reader, *boundedZipInitReader, *os.File, os.FileInfo, int64, int64, uint32, bool, error) {
	cdOffset, cdSize, _, cdEntries, ok, err := findZipEOCD(f, info.Size(), ledger)
	if err != nil {
		_ = f.Close()
		return nil, nil, nil, nil, 0, 0, 0, false, err
	}
	if !ok {
		_ = f.Close()
		return nil, nil, nil, nil, 0, 0, 0, false, zip.ErrFormat
	}
	if cdSize > maxZipCentralDirBytes {
		_ = f.Close()
		return nil, nil, nil, nil, 0, 0, 0, false, fmt.Errorf("zip central directory size (%d bytes) exceeds limit (%d bytes)", cdSize, maxZipCentralDirBytes)
	}
	if cdEntries > maxZipCentralDirEntries {
		_ = f.Close()
		return nil, nil, nil, nil, 0, 0, 0, false, fmt.Errorf("zip central directory entry count (%d) exceeds limit (%d)", cdEntries, maxZipCentralDirEntries)
	}
	remQuota := ledger.remainingReadBytes()
	if cdSize > remQuota {
		_ = f.Close()
		return nil, nil, nil, nil, 0, 0, 0, false, readQuotaExceededError()
	}

	var (
		tailBuf      []byte
		cdCRC        uint32
		cdVerifiable bool
	)
	tailLen := info.Size() - cdOffset
	if tailLen > 0 && tailLen <= maxZipVerifyDirBytes && tailLen <= remQuota {
		tailBuf = make([]byte, tailLen)
		n, readErr := f.ReadAt(tailBuf, cdOffset)
		if n > 0 {
			if qErr := ledger.recordReadBytes(int64(n)); qErr != nil {
				_ = f.Close()
				return nil, nil, nil, nil, 0, 0, 0, false, qErr
			}
		}
		if readErr != nil {
			_ = f.Close()
			return nil, nil, nil, nil, 0, 0, 0, false, readErr
		}
		if int64(n) != tailLen {
			_ = f.Close()
			return nil, nil, nil, nil, 0, 0, 0, false, io.ErrUnexpectedEOF
		}
		cdCRC = crc32.ChecksumIEEE(tailBuf)
		cdVerifiable = true
		remQuota = ledger.remainingReadBytes()
	}

	br := newBoundedZipInitReader(f, maxZipCentralDirBytes+maxZipInitOverheadBytes, remQuota, cdOffset, tailBuf)
	zr, err := zip.NewReader(br, info.Size())
	br.disable()
	diskBytesRead := br.diskBytesRead
	var quotaErr error
	if diskBytesRead > 0 {
		quotaErr = ledger.recordReadBytes(diskBytesRead)
	}
	if br.limitErr != nil {
		_ = f.Close()
		return nil, nil, nil, nil, 0, 0, 0, false, br.limitErr
	}
	if err != nil {
		_ = f.Close()
		if quotaErr != nil {
			return nil, nil, nil, nil, 0, 0, 0, false, quotaErr
		}
		return nil, nil, nil, nil, 0, 0, 0, false, err
	}
	if quotaErr != nil {
		_ = f.Close()
		return nil, nil, nil, nil, 0, 0, 0, false, quotaErr
	}
	if len(zr.File) > maxZipCentralDirEntries {
		_ = f.Close()
		return nil, nil, nil, nil, 0, 0, 0, false, fmt.Errorf("zip central directory entry count (%d) exceeds limit (%d)", len(zr.File), maxZipCentralDirEntries)
	}
	accountedBytes := max(cdSize, br.totalBytesRead)
	return zr, br, f, info, cdOffset, accountedBytes, cdCRC, cdVerifiable, nil
}

// zipArchiveMeta holds immutable, FD-free parsed central directory metadata
// safe for concurrent sharing across stateless turns and sessions.
type zipArchiveMeta struct {
	abs          string
	reader       *zip.Reader
	initReader   *boundedZipInitReader
	size         int64
	modTime      time.Time
	info         os.FileInfo
	cdOffset     int64
	cdSize       int64
	cdCRC        uint32
	cdVerifiable bool

	indexOnce  sync.Once
	indexed    bool
	hasNonNorm bool
	exact      map[string]int
	normOnce   sync.Once
	norm       map[string]int

}

type cachedZipArchive struct {
	*zipArchiveMeta
	file           *os.File
}

type zipEOCDRecord struct {
	cdOffset    int64
	cdSize      int64
	eocdOffset  int64
	cdEntries   uint64
	diskNbr     uint16
	dirDiskNbr  uint16
	diskRecords uint16
}

func findZipEOCDInSlice(buf []byte, bufStart int64) (zipEOCDRecord, bool) {
	const minEOCDLen = 22
	for i := len(buf) - minEOCDLen; i >= 0; i-- {
		if buf[i] != 0x50 || buf[i+1] != 0x4b || buf[i+2] != 0x05 || buf[i+3] != 0x06 {
			continue
		}
		commentLen := int(binary.LittleEndian.Uint16(buf[i+20 : i+22]))
		if i+minEOCDLen+commentLen > len(buf) {
			return zipEOCDRecord{}, false
		}
		return zipEOCDRecord{
			cdOffset:    int64(binary.LittleEndian.Uint32(buf[i+16 : i+20])),
			cdSize:      int64(binary.LittleEndian.Uint32(buf[i+12 : i+16])),
			eocdOffset:  bufStart + int64(i),
			cdEntries:   uint64(binary.LittleEndian.Uint16(buf[i+10 : i+12])),
			diskNbr:     binary.LittleEndian.Uint16(buf[i+4 : i+6]),
			dirDiskNbr:  binary.LittleEndian.Uint16(buf[i+6 : i+8]),
			diskRecords: binary.LittleEndian.Uint16(buf[i+8 : i+10]),
		}, true
	}
	return zipEOCDRecord{}, false
}

var zipEOCDFallbackBufPool = sync.Pool{
	New: func() any {
		return new([maxZipEOCDSearchLen]byte)
	},
}

func readAtWithQuota(f *os.File, buf []byte, off int64, ledger *execLedger) (bool, error) {
	if int64(len(buf)) > ledger.remainingReadBytes() {
		return false, readQuotaExceededError()
	}
	n, err := f.ReadAt(buf, off)
	if n > 0 {
		if qErr := ledger.recordReadBytes(int64(n)); qErr != nil {
			return false, qErr
		}
	}
	if err != nil || n != len(buf) {
		return false, nil
	}
	return true, nil
}

func hasZip64Locator(f *os.File, eocdOffset int64, ledger *execLedger) (bool, error) {
	const zip64LocatorLen = 20
	if f == nil || eocdOffset < zip64LocatorLen {
		return false, nil
	}
	var sig [4]byte
	ok, err := readAtWithQuota(f, sig[:], eocdOffset-zip64LocatorLen, ledger)
	if err != nil || !ok {
		return false, err
	}
	return sig[0] == 0x50 && sig[1] == 0x4b && sig[2] == 0x06 && sig[3] == 0x07, nil
}

func resolveZip64EOCD(f *os.File, size, eocdOffset int64, ledger *execLedger) (cdOffset, cdSize int64, cdEntries uint64, ok bool, err error) {
	const (
		zip64LocatorLen = 20
		zip64EOCDLen    = 56
	)
	if f == nil || size < 0 || eocdOffset < zip64LocatorLen {
		return 0, 0, 0, false, nil
	}
	var loc [zip64LocatorLen]byte
	if readOK, qErr := readAtWithQuota(f, loc[:], eocdOffset-zip64LocatorLen, ledger); qErr != nil || !readOK {
		return 0, 0, 0, false, qErr
	}
	if loc[0] != 0x50 || loc[1] != 0x4b || loc[2] != 0x06 || loc[3] != 0x07 {
		return 0, 0, 0, false, nil
	}
	if binary.LittleEndian.Uint32(loc[4:8]) != 0 || binary.LittleEndian.Uint32(loc[16:20]) != 1 {
		return 0, 0, 0, false, nil
	}
	z64OffU := binary.LittleEndian.Uint64(loc[8:16])
	if z64OffU > uint64(eocdOffset-zip64LocatorLen) {
		return 0, 0, 0, false, nil
	}
	z64Off := int64(z64OffU)
	if z64Off+zip64EOCDLen > eocdOffset-zip64LocatorLen {
		return 0, 0, 0, false, nil
	}
	var z64 [zip64EOCDLen]byte
	if readOK, qErr := readAtWithQuota(f, z64[:], z64Off, ledger); qErr != nil || !readOK {
		return 0, 0, 0, false, qErr
	}
	if z64[0] != 0x50 || z64[1] != 0x4b || z64[2] != 0x06 || z64[3] != 0x06 {
		return 0, 0, 0, false, nil
	}
	cdEntries = binary.LittleEndian.Uint64(z64[32:40])
	cdSizeU := binary.LittleEndian.Uint64(z64[40:48])
	cdOffU := binary.LittleEndian.Uint64(z64[48:56])
	if cdSizeU > uint64(size) || cdOffU > uint64(size) {
		return 0, 0, 0, false, nil
	}
	return int64(cdOffU), int64(cdSizeU), cdEntries, true, nil
}

func findZipEOCD(f *os.File, size int64, ledger *execLedger) (cdOffset, cdSize, eocdOffset int64, cdEntries uint64, ok bool, err error) {
	const (
		minEOCDLen  = 22
		fastTailLen = 1024
		uint16Max   = 0xffff
		uint32Max   = 0xffffffff
	)
	if f == nil || size < minEOCDLen {
		return 0, 0, 0, 0, false, nil
	}

	var tailBuf [fastTailLen]byte
	tailLen := int(min(size, int64(fastTailLen)))
	tailStart := size - int64(tailLen)
	if readOK, qErr := readAtWithQuota(f, tailBuf[:tailLen], tailStart, ledger); qErr != nil || !readOK {
		return 0, 0, 0, 0, false, qErr
	}
	eocd, found := findZipEOCDInSlice(tailBuf[:tailLen], tailStart)
	if !found && size > int64(fastTailLen) {
		searchLen := int(min(size, int64(maxZipEOCDSearchLen)))
		if int64(searchLen) > ledger.remainingReadBytes() {
			return 0, 0, 0, 0, false, readQuotaExceededError()
		}
		searchStart := size - int64(searchLen)
		bufPtr := zipEOCDFallbackBufPool.Get().(*[maxZipEOCDSearchLen]byte)
		defer zipEOCDFallbackBufPool.Put(bufPtr)
		searchBuf := bufPtr[:searchLen]
		if readOK, qErr := readAtWithQuota(f, searchBuf, searchStart, ledger); qErr != nil || !readOK {
			return 0, 0, 0, 0, false, qErr
		}
		eocd, found = findZipEOCDInSlice(searchBuf, searchStart)
	}
	if !found {
		return 0, 0, 0, 0, false, nil
	}

	needZip64 := eocd.cdSize == uint32Max || eocd.cdOffset == uint32Max
	maybeZip64 := eocd.diskNbr == uint16Max ||
		eocd.dirDiskNbr == uint16Max ||
		eocd.diskRecords == uint16Max ||
		eocd.cdEntries == uint16Max ||
		eocd.cdSize == uint16Max
	checkZip64 := needZip64
	if !checkZip64 && maybeZip64 {
		var qErr error
		checkZip64, qErr = hasZip64Locator(f, eocd.eocdOffset, ledger)
		if qErr != nil {
			return 0, 0, 0, 0, false, qErr
		}
	}
	if checkZip64 {
		z64Off, z64Size, z64Entries, z64OK, qErr := resolveZip64EOCD(f, size, eocd.eocdOffset, ledger)
		if qErr != nil {
			return 0, 0, 0, 0, false, qErr
		}
		if !z64OK {
			return 0, 0, 0, 0, false, nil
		}
		eocd.cdOffset, eocd.cdSize, eocd.cdEntries = z64Off, z64Size, z64Entries
	}

	if eocd.cdOffset < 0 || eocd.cdSize < 0 || eocd.cdOffset > eocd.eocdOffset || eocd.cdSize > eocd.eocdOffset-eocd.cdOffset || eocd.eocdOffset >= size {
		return 0, 0, 0, 0, false, nil
	}
	return eocd.cdOffset, eocd.cdSize, eocd.eocdOffset, eocd.cdEntries, true, nil
}

var zipVerifyBufPool = sync.Pool{
	New: func() any {
		return new([64 * 1024]byte)
	},
}

func crc32FileRange(f *os.File, offset, length int64, ledger *execLedger) (uint32, bool, error) {
	if f == nil || offset < 0 || length < 0 {
		return 0, false, nil
	}
	if length > ledger.remainingReadBytes() {
		return 0, false, readQuotaExceededError()
	}
	bufPtr := zipVerifyBufPool.Get().(*[64 * 1024]byte)
	defer zipVerifyBufPool.Put(bufPtr)
	buf := bufPtr[:]
	var crc uint32
	off := offset
	remaining := length
	for remaining > 0 {
		chunk := int(min(remaining, int64(len(buf))))
		n, err := f.ReadAt(buf[:chunk], off)
		if n > 0 {
			if qErr := ledger.recordReadBytes(int64(n)); qErr != nil {
				return 0, false, qErr
			}
		}
		if err != nil || n != chunk {
			return 0, false, nil
		}
		crc = crc32.Update(crc, crc32.IEEETable, buf[:n])
		off += int64(n)
		remaining -= int64(n)
	}
	return crc, true, nil
}

func normalizeZipEntryName(name string) string {
	return filepath.ToSlash(strings.TrimPrefix(strings.TrimPrefix(name, "./"), "/"))
}

func (m *zipArchiveMeta) ensureIndex() {
	m.indexOnce.Do(func() {
		n := len(m.reader.File)
		exact := make(map[string]int, n)
		hasNonNorm := false
		for i, f := range m.reader.File {
			if _, exists := exact[f.Name]; !exists {
				exact[f.Name] = i
			}
			if !hasNonNorm && normalizeZipEntryName(f.Name) != f.Name {
				hasNonNorm = true
			}
		}
		m.exact = exact
		m.hasNonNorm = hasNonNorm
		m.indexed = true
	})
}

func (m *zipArchiveMeta) ensureNormIndex() {
	m.normOnce.Do(func() {
		norm := make(map[string]int, len(m.reader.File))
		for i, f := range m.reader.File {
			fn := normalizeZipEntryName(f.Name)
			if _, exists := norm[fn]; !exists {
				norm[fn] = i
			}
		}
		m.norm = norm
	})
}

func (m *zipArchiveMeta) findEntryWithIndex(entry string) (int, *zip.File) {
	m.ensureIndex()
	if idx, ok := m.exact[entry]; ok {
		return idx, m.reader.File[idx]
	}
	q := normalizeZipEntryName(entry)
	if !m.hasNonNorm {
		if q == entry {
			return -1, nil
		}
		if idx, ok := m.exact[q]; ok {
			return idx, m.reader.File[idx]
		}
		return -1, nil
	}
	m.ensureNormIndex()
	if idx, ok := m.norm[q]; ok {
		return idx, m.reader.File[idx]
	}
	return -1, nil
}

func (m *zipArchiveMeta) findEntry(entry string) *zip.File {
	_, f := m.findEntryWithIndex(entry)
	return f
}

type zipArchiveCache struct {
	maxOpen      int
	maxCDBytes   int64
	totalCDBytes int64
	entries      []*cachedZipArchive // ordered LRU (index 0) -> MRU (last index)
}

func newZipArchiveCache(maxOpen int) *zipArchiveCache {
	if maxOpen <= 0 {
		maxOpen = maxCachedZipArchives
	}
	return &zipArchiveCache{
		maxOpen:    maxOpen,
		maxCDBytes: maxCachedZipDirBytes,
		entries:    make([]*cachedZipArchive, 0, maxOpen),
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
	if e.cdSize > 0 {
		c.totalCDBytes -= e.cdSize
		if c.totalCDBytes < 0 {
			c.totalCDBytes = 0
		}
	}
	if e.initReader != nil {
		e.initReader.detach()
	}
	if e.file != nil {
		_ = e.file.Close()
		e.file = nil
	}
	copy(c.entries[idx:], c.entries[idx+1:])
	c.entries[len(c.entries)-1] = nil
	c.entries = c.entries[:len(c.entries)-1]
}

type zipVerifyMode uint8

const (
	zipVerifyNone zipVerifyMode = iota
	zipVerifyMeta
	zipVerifyFull
)

func (c *zipArchiveCache) get(abs string, verifyDisk bool, ledger *execLedger) (*cachedZipArchive, error) {
	return c.getWithOpener(abs, verifyDisk, ledger, safepath.OpenRegularFileReadOnly, os.Lstat)
}

func (c *zipArchiveCache) getWithOpener(
	abs string,
	verifyDisk bool,
	ledger *execLedger,
	openFn func(string) (*os.File, os.FileInfo, error),
	lstatFn func(string) (os.FileInfo, error),
) (*cachedZipArchive, error) {
	mode := zipVerifyNone
	if verifyDisk {
		mode = zipVerifyFull
	}
	return c.getWithMode(abs, mode, ledger, openFn, lstatFn)
}

func (c *zipArchiveCache) evictForInsert(cdSize int64) {
	for len(c.entries) > 0 && (len(c.entries) >= c.maxOpen || (c.maxCDBytes > 0 && c.totalCDBytes+cdSize > c.maxCDBytes)) {
		c.removeAt(0)
	}
}

func (c *zipArchiveCache) getWithMode(
	abs string,
	mode zipVerifyMode,
	ledger *execLedger,
	openFn func(string) (*os.File, os.FileInfo, error),
	lstatFn func(string) (os.FileInfo, error),
) (*cachedZipArchive, error) {
	if lstatFn == nil {
		lstatFn = os.Lstat
	}
	if idx := c.indexOf(abs); idx >= 0 {
		e := c.entries[idx]
		switch mode {
		case zipVerifyNone:
			return c.promoteToMRU(idx), nil
		case zipVerifyMeta, zipVerifyFull:
			info, err := lstatFn(abs)
			fresh := err == nil &&
				info.Mode().IsRegular() &&
				os.SameFile(e.info, info) &&
				info.Size() == e.size &&
				info.ModTime().Equal(e.modTime)
			if fresh && mode == zipVerifyFull {
				fresh = e.cdVerifiable
				if fresh {
					crc, ok, qErr := crc32FileRange(e.file, e.cdOffset, e.size-e.cdOffset, ledger)
					if qErr != nil {
						return nil, qErr
					}
					fresh = ok && crc == e.cdCRC
				}
			}
			if !fresh {
				c.removeAt(idx)
			} else {
				return c.promoteToMRU(idx), nil
			}
		}
	}

	var (
		zr            *zip.Reader
		br            *boundedZipInitReader
		f             *os.File
		info          os.FileInfo
		cdOffset      int64
		cdSize        int64
		cdCRC         uint32
		cdVerifiable  bool
			err           error
	)
	zr, br, f, info, cdOffset, cdSize, cdCRC, cdVerifiable, err = openZipReaderWith(abs, ledger, openFn)
	if err != nil {
		return nil, err
	}

	meta := &zipArchiveMeta{
		abs:           abs,
		reader:        zr,
		initReader:    br,
		size:          info.Size(),
		modTime:       info.ModTime(),
		info:          info,
		cdOffset:      cdOffset,
		cdSize:        cdSize,
		cdCRC:         cdCRC,
		cdVerifiable:  cdVerifiable,
	}
	c.evictForInsert(cdSize)

	entry := &cachedZipArchive{
		zipArchiveMeta: meta,
		file:           f,
	}
	c.entries = append(c.entries, entry)
	c.totalCDBytes += cdSize
	return entry, nil
}

func (c *zipArchiveCache) invalidatePath(abs string) {
	if idx := c.indexOf(abs); idx >= 0 {
		c.removeAt(idx)
	}
}

func (c *zipArchiveCache) closeAll() {
	for i, e := range c.entries {
		if e != nil {
			if e.initReader != nil {
				e.initReader.detach()
			}
			if e.file != nil {
				_ = e.file.Close()
				e.file = nil
			}
		}
		c.entries[i] = nil
	}
	c.entries = c.entries[:0]
	c.totalCDBytes = 0
}

func (s *sandbox) getZipArchive(abs string) (*cachedZipArchive, error) {
	if s.zipCache == nil {
		s.zipCache = newZipArchiveCache(maxCachedZipArchives)
		if s.session != nil {
			s.session.zipCache = s.zipCache
		}
	}
	if globalJobs.HasRunningJobs() {
		s.hadRunningJobs = true
	}
	var mode zipVerifyMode
	switch {
	case !s.zipVerified[abs]:
		mode = zipVerifyFull
	case s.readOnly:
		mode = zipVerifyNone
	case s.shellExecuted || s.hadRunningJobs:
		mode = zipVerifyFull
	default:
		mode = zipVerifyMeta
	}
	za, err := s.zipCache.getWithMode(abs, mode, s.ledger, s.openRegularFileReadOnly, s.lstatPath)
	if err != nil {
		return nil, err
	}
	if !s.zipVerified[abs] && (s.readOnly || za.cdVerifiable) {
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
