package main

import (
	"archive/zip"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"code-mode-mcp/internal/safepath"
)

const (
	maxCachedZipArchives    = 8
	maxZipCentralDirBytes   = 8 * 1024 * 1024
	maxZipCentralDirEntries = 50_000
	maxZipVerifyDirBytes    = maxZipCentralDirBytes + 128*1024 + 65557
	maxCachedZipDirBytes    = 16 * 1024 * 1024
	defaultZipCacheIdleTTL  = 5 * time.Minute
)

func openZipReader(abs string, ledger *execLedger) (*zip.Reader, *os.File, os.FileInfo, int64, int64, error) {
	return openZipReaderWith(abs, ledger, safepath.OpenRegularFileReadOnly)
}

func openZipReaderWith(abs string, ledger *execLedger, openFn func(string) (*os.File, os.FileInfo, error)) (*zip.Reader, *os.File, os.FileInfo, int64, int64, error) {
	if openFn == nil {
		openFn = safepath.OpenRegularFileReadOnly
	}
	f, info, err := openFn(abs)
	if err != nil {
		return nil, nil, nil, 0, 0, err
	}
	return openZipReaderFromFile(f, info, ledger)
}

func openZipReaderFromFile(f *os.File, info os.FileInfo, ledger *execLedger) (*zip.Reader, *os.File, os.FileInfo, int64, int64, error) {
	cdOffset, cdSize, _, cdEntries, ok := findZipEOCD(f, info.Size())
	if !ok {
		_ = f.Close()
		return nil, nil, nil, 0, 0, zip.ErrFormat
	}
	if cdSize > maxZipCentralDirBytes {
		_ = f.Close()
		return nil, nil, nil, 0, 0, fmt.Errorf("zip central directory size (%d bytes) exceeds limit (%d bytes)", cdSize, maxZipCentralDirBytes)
	}
	if cdEntries > maxZipCentralDirEntries {
		_ = f.Close()
		return nil, nil, nil, 0, 0, fmt.Errorf("zip central directory entry count (%d) exceeds limit (%d)", cdEntries, maxZipCentralDirEntries)
	}
	if cdSize > ledger.remainingReadBytes() {
		_ = f.Close()
		return nil, nil, nil, 0, 0, readQuotaExceededError()
	}
	if err := ledger.recordReadBytes(cdSize); err != nil {
		_ = f.Close()
		return nil, nil, nil, 0, 0, err
	}
	zr, err := zip.NewReader(f, info.Size())
	if err != nil {
		_ = f.Close()
		return nil, nil, nil, 0, 0, err
	}
	if len(zr.File) > maxZipCentralDirEntries {
		_ = f.Close()
		return nil, nil, nil, 0, 0, fmt.Errorf("zip central directory entry count (%d) exceeds limit (%d)", len(zr.File), maxZipCentralDirEntries)
	}
	return zr, f, info, cdOffset, cdSize, nil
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
	cdCRC        uint32
	cdVerifiable bool
	lastUsed     time.Time

	refMu   sync.Mutex
	refs    int
	evicted bool

	indexMu    sync.RWMutex
	lookups    int
	indexed    bool
	hasNonNorm bool
	exact      map[string]*zip.File
	norm       map[string]*zip.File
}

func (c *cachedZipArchive) acquire() {
	c.refMu.Lock()
	c.refs++
	c.refMu.Unlock()
}

func (c *cachedZipArchive) release() {
	c.refMu.Lock()
	if c.refs > 0 {
		c.refs--
	}
	var f *os.File
	if c.refs == 0 && c.evicted && c.file != nil {
		f = c.file
		c.file = nil
	}
	c.refMu.Unlock()
	if f != nil {
		_ = f.Close()
	}
}

func (c *cachedZipArchive) markEvicted() {
	c.refMu.Lock()
	c.evicted = true
	var f *os.File
	if c.refs == 0 && c.file != nil {
		f = c.file
		c.file = nil
	}
	c.refMu.Unlock()
	if f != nil {
		_ = f.Close()
	}
}

func findZipEOCDInSlice(buf []byte, bufStart int64) (cdOffset, cdSize, eocdOffset int64, cdEntries uint64, ok bool) {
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
		cdEntries = uint64(binary.LittleEndian.Uint16(buf[i+10 : i+12]))
		cdSize = int64(binary.LittleEndian.Uint32(buf[i+12 : i+16]))
		cdOffset = int64(binary.LittleEndian.Uint32(buf[i+16 : i+20]))
		return cdOffset, cdSize, eocdOffset, cdEntries, true
	}
	return 0, 0, 0, 0, false
}

func hasZip64Locator(f *os.File, eocdOffset int64) bool {
	const zip64LocatorLen = 20
	if f == nil || eocdOffset < zip64LocatorLen {
		return false
	}
	var sig [4]byte
	n, err := f.ReadAt(sig[:], eocdOffset-zip64LocatorLen)
	return err == nil && n == len(sig) && sig[0] == 0x50 && sig[1] == 0x4b && sig[2] == 0x06 && sig[3] == 0x07
}

func resolveZip64EOCD(f *os.File, size, eocdOffset int64) (cdOffset, cdSize int64, cdEntries uint64, ok bool) {
	const (
		zip64LocatorLen = 20
		zip64EOCDLen    = 56
	)
	if f == nil || size < 0 || eocdOffset < zip64LocatorLen {
		return 0, 0, 0, false
	}
	var loc [zip64LocatorLen]byte
	if n, err := f.ReadAt(loc[:], eocdOffset-zip64LocatorLen); err != nil || n != zip64LocatorLen {
		return 0, 0, 0, false
	}
	if loc[0] != 0x50 || loc[1] != 0x4b || loc[2] != 0x06 || loc[3] != 0x07 {
		return 0, 0, 0, false
	}
	if binary.LittleEndian.Uint32(loc[4:8]) != 0 || binary.LittleEndian.Uint32(loc[16:20]) != 1 {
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
	cdEntries = binary.LittleEndian.Uint64(z64[32:40])
	cdSizeU := binary.LittleEndian.Uint64(z64[40:48])
	cdOffU := binary.LittleEndian.Uint64(z64[48:56])
	if cdSizeU > uint64(size) || cdOffU > uint64(size) {
		return 0, 0, 0, false
	}
	return int64(cdOffU), int64(cdSizeU), cdEntries, true
}

func findZipEOCD(f *os.File, size int64) (cdOffset, cdSize, eocdOffset int64, cdEntries uint64, ok bool) {
	const (
		minEOCDLen       = 22
		maxEOCDSearchLen = 65535 + minEOCDLen
		fastTailLen      = 1024
		uint16Max        = 0xffff
		uint32Max        = 0xffffffff
	)
	if f == nil || size < minEOCDLen {
		return 0, 0, 0, 0, false
	}

	var tailBuf [fastTailLen]byte
	tailLen := int(min(size, int64(fastTailLen)))
	tailStart := size - int64(tailLen)
	if n, err := f.ReadAt(tailBuf[:tailLen], tailStart); err != nil || n != tailLen {
		return 0, 0, 0, 0, false
	}
	cdOffset, cdSize, eocdOffset, cdEntries, ok = findZipEOCDInSlice(tailBuf[:tailLen], tailStart)
	if !ok && size > int64(fastTailLen) {
		searchLen := int(min(size, int64(maxEOCDSearchLen)))
		searchStart := size - int64(searchLen)
		searchBuf := make([]byte, searchLen)
		if n, err := f.ReadAt(searchBuf, searchStart); err != nil || n != searchLen {
			return 0, 0, 0, 0, false
		}
		cdOffset, cdSize, eocdOffset, cdEntries, ok = findZipEOCDInSlice(searchBuf, searchStart)
	}
	if !ok {
		return 0, 0, 0, 0, false
	}

	needZip64 := cdSize == uint32Max || cdOffset == uint32Max
	if needZip64 || (cdEntries == uint16Max && hasZip64Locator(f, eocdOffset)) {
		z64Off, z64Size, z64Entries, z64OK := resolveZip64EOCD(f, size, eocdOffset)
		if z64OK {
			cdOffset, cdSize, cdEntries = z64Off, z64Size, z64Entries
		} else if needZip64 {
			return 0, 0, 0, 0, false
		}
	}

	if cdOffset < 0 || cdSize < 0 || cdOffset > eocdOffset || cdSize > eocdOffset-cdOffset || eocdOffset >= size {
		return 0, 0, 0, 0, false
	}
	return cdOffset, cdSize, eocdOffset, cdEntries, true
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

func computeZipDirFingerprintAt(f *os.File, size, cdOffset, cdSize int64) (uint32, bool) {
	tailLen := size - cdOffset
	if tailLen < 0 || tailLen > maxZipVerifyDirBytes || cdSize > maxZipVerifyDirBytes {
		return 0, false
	}
	return crc32FileRange(f, cdOffset, tailLen)
}

func computeZipDirFingerprint(f *os.File, size int64) (cdOffset int64, crc uint32, ok bool) {
	cdOffset, cdSize, _, _, ok := findZipEOCD(f, size)
	if !ok {
		return 0, 0, false
	}
	crc, ok = computeZipDirFingerprintAt(f, size, cdOffset, cdSize)
	if !ok {
		return cdOffset, 0, false
	}
	return cdOffset, crc, true
}

func normalizeZipEntryName(name string) string {
	return filepath.ToSlash(strings.TrimPrefix(strings.TrimPrefix(name, "./"), "/"))
}

func linearFindZipEntry(files []*zip.File, entry string) (match *zip.File, sawNonNorm bool) {
	var normMatch *zip.File
	q := normalizeZipEntryName(entry)
	for _, f := range files {
		fn := normalizeZipEntryName(f.Name)
		if !sawNonNorm && fn != f.Name {
			sawNonNorm = true
		}
		if f.Name == entry {
			return f, sawNonNorm
		}
		if normMatch == nil && fn == q {
			normMatch = f
		}
	}
	return normMatch, sawNonNorm
}

func (c *cachedZipArchive) ensureIndexLocked() {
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

func (c *cachedZipArchive) ensureNormIndexLocked() {
	c.norm = make(map[string]*zip.File, len(c.reader.File))
	for _, f := range c.reader.File {
		fn := normalizeZipEntryName(f.Name)
		if _, exists := c.norm[fn]; !exists {
			c.norm[fn] = f
		}
	}
}

func (c *cachedZipArchive) findEntry(entry string) *zip.File {
	c.indexMu.RLock()
	if c.indexed {
		if f, ok := c.exact[entry]; ok {
			c.indexMu.RUnlock()
			return f
		}
		q := normalizeZipEntryName(entry)
		if !c.hasNonNorm {
			if q == entry {
				c.indexMu.RUnlock()
				return nil
			}
			f := c.exact[q]
			c.indexMu.RUnlock()
			return f
		}
		if c.norm != nil {
			f := c.norm[q]
			c.indexMu.RUnlock()
			return f
		}
	}
	c.indexMu.RUnlock()

	c.indexMu.Lock()
	defer c.indexMu.Unlock()

	if !c.indexed {
		if c.lookups == 0 {
			c.lookups = 1
			match, sawNonNorm := linearFindZipEntry(c.reader.File, entry)
			if sawNonNorm {
				c.hasNonNorm = true
			}
			return match
		}
		c.ensureIndexLocked()
	}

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
		c.ensureNormIndexLocked()
	}
	return c.norm[q]
}

type zipArchiveCache struct {
	mu            sync.Mutex
	maxOpen       int
	maxCDBytes    int64
	totalCDBytes  int64
	idleTTL       time.Duration
	now           func() time.Time
	sweepTimer    *time.Timer
	sweepDeadline time.Time
	sweepGen      uint64
	entries       []*cachedZipArchive // ordered LRU (index 0) -> MRU (last index)
}

var globalZipArchiveCache = newGlobalZipArchiveCache(maxCachedZipArchives, defaultZipCacheIdleTTL)

func newZipArchiveCache(maxOpen int) *zipArchiveCache {
	return newGlobalZipArchiveCache(maxOpen, 0)
}

func newGlobalZipArchiveCache(maxOpen int, idleTTL time.Duration) *zipArchiveCache {
	if maxOpen <= 0 {
		maxOpen = maxCachedZipArchives
	}
	return &zipArchiveCache{
		maxOpen:    maxOpen,
		maxCDBytes: maxCachedZipDirBytes,
		idleTTL:    idleTTL,
		entries:    make([]*cachedZipArchive, 0, maxOpen),
	}
}

func (c *zipArchiveCache) nowTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *zipArchiveCache) indexOfLocked(abs string) int {
	for i, e := range c.entries {
		if e.abs == abs {
			return i
		}
	}
	return -1
}

func (c *zipArchiveCache) indexOfEntryLocked(target *cachedZipArchive) int {
	for i, e := range c.entries {
		if e == target {
			return i
		}
	}
	return -1
}

func (c *zipArchiveCache) promoteToMRULocked(idx int) *cachedZipArchive {
	e := c.entries[idx]
	last := len(c.entries) - 1
	if idx != last {
		copy(c.entries[idx:], c.entries[idx+1:])
		c.entries[last] = e
	}
	return e
}

func (c *zipArchiveCache) stopSweepLocked() {
	c.sweepGen++
	if c.sweepTimer != nil {
		c.sweepTimer.Stop()
		c.sweepTimer = nil
	}
	c.sweepDeadline = time.Time{}
}

func (c *zipArchiveCache) scheduleSweepLocked(now time.Time) {
	if c.idleTTL <= 0 || c.now != nil {
		return
	}
	if len(c.entries) == 0 {
		c.stopSweepLocked()
		return
	}
	var earliest time.Time
	for _, e := range c.entries {
		if e == nil || e.lastUsed.IsZero() {
			continue
		}
		if earliest.IsZero() || e.lastUsed.Before(earliest) {
			earliest = e.lastUsed
		}
	}
	if earliest.IsZero() {
		return
	}
	nextExpiry := earliest.Add(c.idleTTL)
	if c.sweepTimer != nil && !c.sweepDeadline.IsZero() && !nextExpiry.Before(c.sweepDeadline) {
		return
	}
	if c.sweepTimer != nil {
		c.sweepTimer.Stop()
	}
	c.sweepGen++
	gen := c.sweepGen
	delay := max(nextExpiry.Sub(now), time.Millisecond)
	c.sweepDeadline = nextExpiry
	c.sweepTimer = time.AfterFunc(delay, func() {
		c.sweepExpired(gen)
	})
}

func (c *zipArchiveCache) sweepExpired(gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sweepGen != gen {
		return
	}
	c.sweepTimer = nil
	c.sweepDeadline = time.Time{}
	now := c.nowTime()
	c.pruneExpiredLocked(now)
	c.scheduleSweepLocked(now)
}

func (c *zipArchiveCache) removeAtLocked(idx int) {
	e := c.entries[idx]
	if e != nil && e.cdSize > 0 {
		c.totalCDBytes -= e.cdSize
		if c.totalCDBytes < 0 {
			c.totalCDBytes = 0
		}
	}
	copy(c.entries[idx:], c.entries[idx+1:])
	c.entries[len(c.entries)-1] = nil
	c.entries = c.entries[:len(c.entries)-1]
	if len(c.entries) == 0 {
		c.stopSweepLocked()
	}
	if e != nil {
		e.markEvicted()
	}
}

func (c *zipArchiveCache) pruneExpiredLocked(now time.Time) {
	if c.idleTTL <= 0 || len(c.entries) == 0 {
		return
	}
	for i := 0; i < len(c.entries); {
		e := c.entries[i]
		if !e.lastUsed.IsZero() && now.Sub(e.lastUsed) >= c.idleTTL {
			c.removeAtLocked(i)
			continue
		}
		i++
	}
}

// checkCachedZipFresh verifies containment and freshness of a cached archive by
// opening abs via openFn (which enforces pinned-root openat2 / O_NOFOLLOW
// containment against intermediate directory and leaf symlink swaps).
// When fresh is true, the temporary file descriptor is closed and nil is returned.
// When fresh is false and err is nil, the already-opened (f, info) are returned
// so the caller can parse the updated archive without reopening.
func checkCachedZipFresh(e *cachedZipArchive, abs string, ledger *execLedger, openFn func(string) (*os.File, os.FileInfo, error)) (fresh bool, f *os.File, info os.FileInfo, evict bool, err error) {
	if openFn == nil {
		openFn = safepath.OpenRegularFileReadOnly
	}
	f, info, err = openFn(abs)
	if err != nil {
		return false, nil, nil, true, err
	}
	metaFresh := info.Mode().IsRegular() &&
		os.SameFile(e.info, info) &&
		info.Size() == e.size &&
		info.ModTime().Equal(e.modTime) &&
		e.cdVerifiable
	if !metaFresh {
		return false, f, info, true, nil
	}
	if e.cdSize > ledger.remainingReadBytes() {
		_ = f.Close()
		return false, nil, nil, false, readQuotaExceededError()
	}
	crc, ok := crc32FileRange(e.file, e.cdOffset, e.size-e.cdOffset)
	if !ok || crc != e.cdCRC {
		return false, f, info, true, nil
	}
	_ = f.Close()
	if err := ledger.recordReadBytes(e.cdSize); err != nil {
		return false, nil, nil, false, err
	}
	return true, nil, nil, false, nil
}

func (c *zipArchiveCache) get(abs string, verifyDisk bool, ledger *execLedger) (*cachedZipArchive, error) {
	return c.getWithOpener(abs, verifyDisk, ledger, safepath.OpenRegularFileReadOnly)
}

func (c *zipArchiveCache) getWithOpener(abs string, verifyDisk bool, ledger *execLedger, openFn func(string) (*os.File, os.FileInfo, error)) (*cachedZipArchive, error) {
	return c.getOrAcquire(abs, verifyDisk, false, ledger, openFn)
}

func (c *zipArchiveCache) acquire(abs string, verifyDisk bool, ledger *execLedger) (*cachedZipArchive, error) {
	return c.acquireWithOpener(abs, verifyDisk, ledger, safepath.OpenRegularFileReadOnly)
}

func (c *zipArchiveCache) acquireWithOpener(abs string, verifyDisk bool, ledger *execLedger, openFn func(string) (*os.File, os.FileInfo, error)) (*cachedZipArchive, error) {
	return c.getOrAcquire(abs, verifyDisk, true, ledger, openFn)
}

func (c *zipArchiveCache) getOrAcquire(abs string, verifyDisk bool, refCounted bool, ledger *execLedger, openFn func(string) (*os.File, os.FileInfo, error)) (*cachedZipArchive, error) {
	now := c.nowTime()
	var (
		reopenFile *os.File
		reopenInfo os.FileInfo
	)

	c.mu.Lock()
	c.pruneExpiredLocked(now)
	if idx := c.indexOfLocked(abs); idx >= 0 {
		e := c.entries[idx]
		if !verifyDisk {
			e.lastUsed = now
			if refCounted {
				e.acquire()
			}
			c.promoteToMRULocked(idx)
			c.scheduleSweepLocked(now)
			c.mu.Unlock()
			return e, nil
		}
		// Hold a reference while verifying disk freshness outside c.mu so
		// concurrent eviction cannot close e.file mid-read.
		e.acquire()
		c.mu.Unlock()

		fresh, f, info, evict, checkErr := checkCachedZipFresh(e, abs, ledger, openFn)
		if checkErr != nil {
			if evict {
				c.mu.Lock()
				if curIdx := c.indexOfEntryLocked(e); curIdx >= 0 {
					c.removeAtLocked(curIdx)
				}
				c.mu.Unlock()
			}
			e.release()
			return nil, checkErr
		}
		if fresh {
			verifyNow := c.nowTime()
			c.mu.Lock()
			if curIdx := c.indexOfEntryLocked(e); curIdx >= 0 {
				e.lastUsed = verifyNow
				c.promoteToMRULocked(curIdx)
				c.scheduleSweepLocked(verifyNow)
				if !refCounted {
					e.release()
				}
				c.mu.Unlock()
				return e, nil
			}
			c.mu.Unlock()
			// Entry was concurrently evicted while we were verifying; release
			// our temporary ref and fall through to open fresh.
			e.release()
		} else {
			c.mu.Lock()
			if curIdx := c.indexOfEntryLocked(e); curIdx >= 0 {
				c.removeAtLocked(curIdx)
			}
			c.mu.Unlock()
			e.release()
			reopenFile = f
			reopenInfo = info
		}
	} else {
		c.mu.Unlock()
	}

	var (
		zr       *zip.Reader
		f        *os.File
		info     os.FileInfo
		cdOffset int64
		cdSize   int64
		err      error
	)
	if reopenFile != nil {
		zr, f, info, cdOffset, cdSize, err = openZipReaderFromFile(reopenFile, reopenInfo, ledger)
	} else {
		zr, f, info, cdOffset, cdSize, err = openZipReaderWith(abs, ledger, openFn)
	}
	if err != nil {
		return nil, err
	}
	cdCRC, cdVerifiable := computeZipDirFingerprintAt(f, info.Size(), cdOffset, cdSize)
	openNow := c.nowTime()
	entry := &cachedZipArchive{
		abs:          abs,
		reader:       zr,
		file:         f,
		size:         info.Size(),
		modTime:      info.ModTime(),
		info:         info,
		cdOffset:     cdOffset,
		cdSize:       cdSize,
		cdCRC:        cdCRC,
		cdVerifiable: cdVerifiable,
		lastUsed:     openNow,
	}
	if refCounted {
		entry.refs = 1
	}

	c.mu.Lock()
	c.pruneExpiredLocked(openNow)
	if idx := c.indexOfLocked(abs); idx >= 0 {
		c.removeAtLocked(idx)
	}
	for len(c.entries) > 0 && (len(c.entries) >= c.maxOpen || (c.maxCDBytes > 0 && c.totalCDBytes+cdSize > c.maxCDBytes)) {
		c.removeAtLocked(0)
	}
	c.entries = append(c.entries, entry)
	c.totalCDBytes += cdSize
	c.scheduleSweepLocked(openNow)
	c.mu.Unlock()
	return entry, nil
}

func (c *zipArchiveCache) invalidatePath(abs string) {
	if abs == "" {
		return
	}
	cleanAbs := filepath.Clean(abs)
	c.mu.Lock()
	if idx := c.indexOfLocked(cleanAbs); idx >= 0 {
		c.removeAtLocked(idx)
	} else if cleanAbs != abs {
		if idx := c.indexOfLocked(abs); idx >= 0 {
			c.removeAtLocked(idx)
		}
	}
	c.mu.Unlock()
}

func (c *zipArchiveCache) invalidateRoot(root string) {
	if root == "" {
		return
	}
	cleanRoot := filepath.Clean(root)
	c.mu.Lock()
	for i := 0; i < len(c.entries); {
		if safepath.IsWithinRoot(cleanRoot, c.entries[i].abs) {
			c.removeAtLocked(i)
			continue
		}
		i++
	}
	c.mu.Unlock()
}

func (c *zipArchiveCache) closeAll() {
	c.mu.Lock()
	c.stopSweepLocked()
	for i, e := range c.entries {
		c.entries[i] = nil
		if e != nil {
			e.markEvicted()
		}
	}
	c.entries = c.entries[:0]
	c.totalCDBytes = 0
	c.mu.Unlock()
}

func (s *sandbox) findHeldZipArchive(abs string) *cachedZipArchive {
	for i, za := range s.zipHeld {
		if za.abs == abs {
			last := len(s.zipHeld) - 1
			if i != last {
				copy(s.zipHeld[i:], s.zipHeld[i+1:])
				s.zipHeld[last] = za
			}
			return za
		}
	}
	return nil
}

func (s *sandbox) removeHeldZipArchiveAt(idx int) {
	za := s.zipHeld[idx]
	if za != nil && za.cdSize > 0 {
		s.zipHeldCDBytes -= za.cdSize
		if s.zipHeldCDBytes < 0 {
			s.zipHeldCDBytes = 0
		}
	}
	copy(s.zipHeld[idx:], s.zipHeld[idx+1:])
	s.zipHeld[len(s.zipHeld)-1] = nil
	s.zipHeld = s.zipHeld[:len(s.zipHeld)-1]
	if za != nil {
		za.release()
	}
}

func (s *sandbox) releaseHeldZipArchive(abs string) {
	for i, za := range s.zipHeld {
		if za.abs == abs {
			s.removeHeldZipArchiveAt(i)
			return
		}
	}
}

func (s *sandbox) holdZipArchive(za *cachedZipArchive) {
	for len(s.zipHeld) > 0 && (len(s.zipHeld) >= maxCachedZipArchives || s.zipHeldCDBytes+za.cdSize > maxCachedZipDirBytes) {
		s.removeHeldZipArchiveAt(0)
	}
	s.zipHeld = append(s.zipHeld, za)
	if za.cdSize > 0 {
		s.zipHeldCDBytes += za.cdSize
	}
}

func (s *sandbox) releaseZipArchives() {
	for i, za := range s.zipHeld {
		s.zipHeld[i] = nil
		if za != nil {
			za.release()
		}
	}
	s.zipHeld = s.zipHeld[:0]
	s.zipHeldCDBytes = 0
}

func (s *sandbox) getZipArchive(abs string) (*cachedZipArchive, error) {
	canTrustIntraTurn := !s.committedDataDisabled && !globalJobs.HasRunningJobs()
	if s.session != nil || s.zipCache != nil {
		if s.zipCache == nil {
			s.zipCache = newZipArchiveCache(maxCachedZipArchives)
			s.session.zipCache = s.zipCache
		}
		verifyDisk := !canTrustIntraTurn || !s.zipVerified[abs]
		za, err := s.zipCache.getWithOpener(abs, verifyDisk, s.ledger, s.openRegularFileReadOnly)
		if err != nil {
			return nil, err
		}
		if canTrustIntraTurn && !s.zipVerified[abs] {
			if s.zipVerified == nil {
				s.zipVerified = make(map[string]bool)
			}
			s.zipVerified[abs] = true
		}
		return za, nil
	}

	// Stateless turn: acquire a refcounted handle from globalZipArchiveCache,
	// keeping per-turn held refs bounded to maxCachedZipArchives / maxCachedZipDirBytes.
	if canTrustIntraTurn {
		if za := s.findHeldZipArchive(abs); za != nil {
			return za, nil
		}
	} else {
		s.releaseHeldZipArchive(abs)
	}
	if len(s.zipHeld) >= maxCachedZipArchives {
		s.removeHeldZipArchiveAt(0)
	}
	za, err := globalZipArchiveCache.acquireWithOpener(abs, true, s.ledger, s.openRegularFileReadOnly)
	if err != nil {
		return nil, err
	}
	s.holdZipArchive(za)
	return za, nil
}

func (s *sandbox) invalidateZipCachePath(abs string) {
	delete(s.zipVerified, abs)
	s.releaseHeldZipArchive(abs)
	if s.zipCache != nil {
		s.zipCache.invalidatePath(abs)
	}
	globalZipArchiveCache.invalidatePath(abs)
}

func (s *sandbox) invalidateGlobalZipCache() {
	if s.realRoot != "" {
		globalZipArchiveCache.invalidateRoot(s.realRoot)
	}
	if s.root != "" && s.root != s.realRoot {
		globalZipArchiveCache.invalidateRoot(s.root)
	}
	if s.realRoot == "" && s.root == "" && s.pinnedRoot != nil && s.pinnedRoot.Path() != "" {
		globalZipArchiveCache.invalidateRoot(s.pinnedRoot.Path())
	}
}

func (s *sandbox) closeZipCache() {
	hasRoot := s.realRoot != "" || s.root != "" || (s.pinnedRoot != nil && s.pinnedRoot.Path() != "")
	if !hasRoot {
		for abs := range s.zipVerified {
			globalZipArchiveCache.invalidatePath(abs)
		}
		for _, za := range s.zipHeld {
			if za != nil {
				globalZipArchiveCache.invalidatePath(za.abs)
			}
		}
	}
	clear(s.zipVerified)
	s.releaseZipArchives()
	if s.zipCache != nil {
		s.zipCache.closeAll()
	}
	if hasRoot {
		s.invalidateGlobalZipCache()
	}
}
