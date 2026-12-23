package main

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"code-mode-mcp/internal/safepath"
)

func writeTempBytes(t *testing.T, name string, data []byte) (*os.File, int64) {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f, int64(len(data))
}

func buildSyntheticZip64Image(
	cdOffset, cdSize uint64,
	eocdCDOffset, eocdCDSize uint32,
	locSig, z64Sig [4]byte,
	overrideZ64Off *uint64,
	comment []byte,
) (data []byte, eocdOffset int64) {
	const (
		z64Len = 56
		locLen = 20
		eocLen = 22
	)
	// Place dummy data + central directory bytes at the start before the ZIP64 EOCD record.
	const prefixLen = 64
	z64Off := uint64(prefixLen)
	if overrideZ64Off != nil {
		z64Off = *overrideZ64Off
	}

	buf := make([]byte, prefixLen+z64Len+locLen+eocLen+len(comment))

	// ZIP64 EOCD record at prefixLen
	z64 := buf[prefixLen : prefixLen+z64Len]
	copy(z64[0:4], z64Sig[:])
	binary.LittleEndian.PutUint64(z64[4:12], z64Len-12)
	binary.LittleEndian.PutUint64(z64[40:48], cdSize)
	binary.LittleEndian.PutUint64(z64[48:56], cdOffset)

	// ZIP64 EOCD locator immediately before standard EOCD
	locStart := prefixLen + z64Len
	loc := buf[locStart : locStart+locLen]
	copy(loc[0:4], locSig[:])
	binary.LittleEndian.PutUint64(loc[8:16], z64Off)
	binary.LittleEndian.PutUint32(loc[16:20], 1)

	// Standard EOCD record
	eocdStart := locStart + locLen
	eoc := buf[eocdStart : eocdStart+eocLen]
	copy(eoc[0:4], []byte{0x50, 0x4b, 0x05, 0x06})
	binary.LittleEndian.PutUint32(eoc[12:16], eocdCDSize)
	binary.LittleEndian.PutUint32(eoc[16:20], eocdCDOffset)
	binary.LittleEndian.PutUint16(eoc[20:22], uint16(len(comment)))
	copy(buf[eocdStart+eocLen:], comment)

	return buf, int64(eocdStart)
}

func TestFindZipEOCD(t *testing.T) {
	validLocSig := [4]byte{0x50, 0x4b, 0x06, 0x07}
	validZ64Sig := [4]byte{0x50, 0x4b, 0x06, 0x06}

	t.Run("standard_eocd_fast_tail", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.Create("hello.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("world")); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}

		f, size := writeTempBytes(t, "std.zip", buf.Bytes())
		cdOff, cdSize, eocdOff, cdEntries, ok := findZipEOCD(f, size)
		if !ok {
			t.Fatalf("expected standard EOCD to be found")
		}
		if cdOff <= 0 || cdSize <= 0 || eocdOff != size-22 || cdOff+cdSize != eocdOff || cdEntries != 1 {
			t.Fatalf("unexpected EOCD geometry: cdOff=%d cdSize=%d eocdOff=%d cdEntries=%d size=%d", cdOff, cdSize, eocdOff, cdEntries, size)
		}
	})

	t.Run("comment_fallback_over_fast_tail", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.Create("commented.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("data")); err != nil {
			t.Fatal(err)
		}
		// Comment > 1024 bytes forces the 64 KiB fallback scan in findZipEOCD.
		comment := string(bytes.Repeat([]byte("C"), 2500))
		if err := zw.SetComment(comment); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}

		f, size := writeTempBytes(t, "comment.zip", buf.Bytes())
		cdOff, cdSize, eocdOff, cdEntries, ok := findZipEOCD(f, size)
		if !ok {
			t.Fatalf("expected EOCD with 2500-byte comment to be found via fallback scan")
		}
		wantEOCDOff := size - 22 - int64(len(comment))
		if eocdOff != wantEOCDOff {
			t.Fatalf("eocdOffset=%d, want %d", eocdOff, wantEOCDOff)
		}
		if cdOff <= 0 || cdSize <= 0 || cdOff+cdSize != eocdOff || cdEntries != 1 {
			t.Fatalf("unexpected CD bounds: cdOff=%d cdSize=%d eocdOff=%d cdEntries=%d", cdOff, cdSize, eocdOff, cdEntries)
		}
	})

	t.Run("valid_zip64_headers", func(t *testing.T) {
		cases := []struct {
			name         string
			eocdEntries  uint16
			eocdCDOffset uint32
			eocdCDSize   uint32
			z64Entries   uint64
		}{
			{"both_sentinel", 0xffff, 0xffffffff, 0xffffffff, 75_000},
			{"offset_sentinel_only", 10, 0xffffffff, 16, 10},
			{"size_sentinel_only", 10, 12, 0xffffffff, 10},
			{"entries_16bit_sentinel_only", 0xffff, 12, 32, 70_000},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw, wantEOCDOff := buildSyntheticZip64Image(
					12, 32,
					tc.eocdCDOffset, tc.eocdCDSize,
					validLocSig, validZ64Sig,
					nil, nil,
				)
				// Patch standard EOCD total entries (offset 10..12) and ZIP64 EOCD total entries (offset 32..40).
				binary.LittleEndian.PutUint16(raw[wantEOCDOff+10:wantEOCDOff+12], tc.eocdEntries)
				binary.LittleEndian.PutUint64(raw[64+32:64+40], tc.z64Entries)

				f, size := writeTempBytes(t, tc.name+".zip", raw)
				cdOff, cdSize, eocdOff, cdEntries, ok := findZipEOCD(f, size)
				if !ok {
					t.Fatalf("expected valid ZIP64 EOCD to succeed")
				}
				if cdOff != 12 || cdSize != 32 || eocdOff != wantEOCDOff || cdEntries != tc.z64Entries {
					t.Fatalf("got (cdOff=%d, cdSize=%d, eocdOff=%d, cdEntries=%d), want (12, 32, %d, %d)",
						cdOff, cdSize, eocdOff, cdEntries, wantEOCDOff, tc.z64Entries)
				}
			})
		}
	})

	t.Run("invalid_and_oob_cases", func(t *testing.T) {
		if _, _, _, _, ok := findZipEOCD(nil, 100); ok {
			t.Fatalf("expected nil file to fail")
		}
		shortF, shortSize := writeTempBytes(t, "short.bin", []byte("too short"))
		if _, _, _, _, ok := findZipEOCD(shortF, shortSize); ok {
			t.Fatalf("expected file shorter than minEOCDLen to fail")
		}
		noSigF, noSigSize := writeTempBytes(t, "nosig.bin", bytes.Repeat([]byte("A"), 128))
		if _, _, _, _, ok := findZipEOCD(noSigF, noSigSize); ok {
			t.Fatalf("expected file without EOCD signature to fail")
		}

		// Standard EOCD whose cdOffset + cdSize exceeds eocdOffset.
		badBounds := make([]byte, 64)
		eoc := badBounds[64-22:]
		copy(eoc[0:4], []byte{0x50, 0x4b, 0x05, 0x06})
		binary.LittleEndian.PutUint32(eoc[12:16], 30) // cdSize
		binary.LittleEndian.PutUint32(eoc[16:20], 20) // cdOffset -> 20+30=50 > eocdOffset(42)
		badBoundsF, badBoundsSize := writeTempBytes(t, "oob_std.bin", badBounds)
		if _, _, _, _, ok := findZipEOCD(badBoundsF, badBoundsSize); ok {
			t.Fatalf("expected EOCD with cdOffset+cdSize > eocdOffset to fail")
		}

		// ZIP64 with cdOffset+cdSize > eocdOffset (passes resolveZip64EOCD size check, caught by findZipEOCD bounds check).
		rawZ64OOB, _ := buildSyntheticZip64Image(
			100, 60,
			0xffffffff, 0xffffffff,
			validLocSig, validZ64Sig,
			nil, nil,
		)
		z64OOBF, z64OOBSize := writeTempBytes(t, "oob_z64.bin", rawZ64OOB)
		if _, _, _, _, ok := findZipEOCD(z64OOBF, z64OOBSize); ok {
			t.Fatalf("expected ZIP64 with cdOffset+cdSize > eocdOffset to fail")
		}
	})
}

func TestResolveZip64EOCD(t *testing.T) {
	validLocSig := [4]byte{0x50, 0x4b, 0x06, 0x07}
	validZ64Sig := [4]byte{0x50, 0x4b, 0x06, 0x06}

	t.Run("valid_zip64", func(t *testing.T) {
		raw, eocdOff := buildSyntheticZip64Image(
			16, 40,
			0xffffffff, 0xffffffff,
			validLocSig, validZ64Sig,
			nil, nil,
		)
		binary.LittleEndian.PutUint64(raw[64+32:64+40], 42)
		f, size := writeTempBytes(t, "valid_z64.zip", raw)
		cdOff, cdSize, cdEntries, ok := resolveZip64EOCD(f, size, eocdOff)
		if !ok || cdOff != 16 || cdSize != 40 || cdEntries != 42 {
			t.Fatalf("got (cdOff=%d, cdSize=%d, cdEntries=%d, ok=%v), want (16, 40, 42, true)", cdOff, cdSize, cdEntries, ok)
		}
	})

	t.Run("bad_locator_signature", func(t *testing.T) {
		raw, eocdOff := buildSyntheticZip64Image(
			16, 40,
			0xffffffff, 0xffffffff,
			[4]byte{0x50, 0x4b, 0x00, 0x00}, validZ64Sig,
			nil, nil,
		)
		f, size := writeTempBytes(t, "bad_loc_sig.zip", raw)
		if _, _, _, ok := resolveZip64EOCD(f, size, eocdOff); ok {
			t.Fatalf("expected bad ZIP64 locator signature to fail")
		}
	})

	t.Run("bad_zip64_eocd_signature", func(t *testing.T) {
		raw, eocdOff := buildSyntheticZip64Image(
			16, 40,
			0xffffffff, 0xffffffff,
			validLocSig, [4]byte{0x50, 0x4b, 0x00, 0x00},
			nil, nil,
		)
		f, size := writeTempBytes(t, "bad_z64_sig.zip", raw)
		if _, _, _, ok := resolveZip64EOCD(f, size, eocdOff); ok {
			t.Fatalf("expected bad ZIP64 EOCD signature to fail")
		}
	})

	t.Run("out_of_bounds_offsets", func(t *testing.T) {
		raw, eocdOff := buildSyntheticZip64Image(
			16, 40,
			0xffffffff, 0xffffffff,
			validLocSig, validZ64Sig,
			nil, nil,
		)
		f, size := writeTempBytes(t, "base_z64.zip", raw)

		if _, _, _, ok := resolveZip64EOCD(nil, size, eocdOff); ok {
			t.Fatalf("expected nil file to fail")
		}
		if _, _, _, ok := resolveZip64EOCD(f, -1, eocdOff); ok {
			t.Fatalf("expected negative size to fail")
		}
		if _, _, _, ok := resolveZip64EOCD(f, size, 19); ok {
			t.Fatalf("expected eocdOffset < zip64LocatorLen to fail")
		}

		// z64OffU > eocdOffset - zip64LocatorLen
		pastLoc := uint64(eocdOff - 20 + 1)
		rawPast, eocdPast := buildSyntheticZip64Image(
			16, 40,
			0xffffffff, 0xffffffff,
			validLocSig, validZ64Sig,
			&pastLoc, nil,
		)
		fPast, sizePast := writeTempBytes(t, "z64_off_past_loc.zip", rawPast)
		if _, _, _, ok := resolveZip64EOCD(fPast, sizePast, eocdPast); ok {
			t.Fatalf("expected z64Off past locator start to fail")
		}

		// z64Off + zip64EOCDLen > eocdOffset - zip64LocatorLen
		overlapLoc := uint64(eocdOff - 20 - 55)
		rawOverlap, eocdOverlap := buildSyntheticZip64Image(
			16, 40,
			0xffffffff, 0xffffffff,
			validLocSig, validZ64Sig,
			&overlapLoc, nil,
		)
		fOverlap, sizeOverlap := writeTempBytes(t, "z64_overlap_loc.zip", rawOverlap)
		if _, _, _, ok := resolveZip64EOCD(fOverlap, sizeOverlap, eocdOverlap); ok {
			t.Fatalf("expected z64 record overlapping locator to fail")
		}

		// cdSizeU > size
		rawBigSize, eocdBigSize := buildSyntheticZip64Image(
			16, 1<<40,
			0xffffffff, 0xffffffff,
			validLocSig, validZ64Sig,
			nil, nil,
		)
		fBigSize, sizeBigSize := writeTempBytes(t, "z64_big_cdsize.zip", rawBigSize)
		if _, _, _, ok := resolveZip64EOCD(fBigSize, sizeBigSize, eocdBigSize); ok {
			t.Fatalf("expected cdSizeU > size to fail")
		}

		// cdOffU > size
		rawBigOff, eocdBigOff := buildSyntheticZip64Image(
			1<<40, 16,
			0xffffffff, 0xffffffff,
			validLocSig, validZ64Sig,
			nil, nil,
		)
		fBigOff, sizeBigOff := writeTempBytes(t, "z64_big_cdoff.zip", rawBigOff)
		if _, _, _, ok := resolveZip64EOCD(fBigOff, sizeBigOff, eocdBigOff); ok {
			t.Fatalf("expected cdOffU > size to fail")
		}
	})
}

func TestGlobalZipCacheStatelessReuseAndSameSizeOverwrite(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "stateless.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "pkg/ver.txt", data: []byte("turn-1\n")},
	})
	realPath, err := filepath.EvalSymlinks(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		globalZipArchiveCache.invalidatePath(realPath)
	})

	lookupGlobal := func() (*cachedZipArchive, *os.File) {
		globalZipArchiveCache.mu.Lock()
		defer globalZipArchiveCache.mu.Unlock()
		idx := globalZipArchiveCache.indexOfLocked(realPath)
		if idx < 0 {
			return nil, nil
		}
		e := globalZipArchiveCache.entries[idx]
		return e, e.file
	}

	// Stateless turn 1 opens and caches the archive in globalZipArchiveCache.
	res1 := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code:     `zip.read("stateless.zip", "pkg/ver.txt", 1, 1)`,
	})
	if res1.Error != "" || res1.Result != "turn-1" {
		t.Fatalf("turn 1: got result=%v err=%q, want turn-1", res1.Result, res1.Error)
	}

	entry1, file1 := lookupGlobal()
	if entry1 == nil || file1 == nil {
		t.Fatalf("expected archive to be cached in globalZipArchiveCache after stateless turn 1")
	}

	// Stateless turn 2 on unchanged archive must reuse the exact same *cachedZipArchive and *os.File.
	res2 := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code:     `zip.read("stateless.zip", "pkg/ver.txt", 1, 1)`,
	})
	if res2.Error != "" || res2.Result != "turn-1" {
		t.Fatalf("turn 2: got result=%v err=%q, want turn-1", res2.Result, res2.Error)
	}

	entry2, file2 := lookupGlobal()
	if entry2 != entry1 || file2 != file1 {
		t.Fatalf("expected stateless turn 2 to reuse cached archive (entry1=%p entry2=%p)", entry1, entry2)
	}
	if _, err := file1.Stat(); err != nil {
		t.Fatalf("expected reused file handle to remain open, got err=%v", err)
	}

	// Overwrite archive in place with the exact same byte size.
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "pkg/ver.txt", data: []byte("turn-2\n")},
	})

	// Stateless turn 3 must detect the modified Central Directory CRC-32, close file1, reopen, and return turn-2.
	res3 := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code:     `zip.read("stateless.zip", "pkg/ver.txt", 1, 1)`,
	})
	if res3.Error != "" || res3.Result != "turn-2" {
		t.Fatalf("turn 3: got result=%v err=%q, want turn-2", res3.Result, res3.Error)
	}
	if _, err := file1.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected invalidated handle file1 to be closed, got err=%v", err)
	}
	entry3, _ := lookupGlobal()
	if entry3 == nil || entry3 == entry1 {
		t.Fatalf("expected new *cachedZipArchive after same-size in-place overwrite")
	}
}

func TestZipCacheDeferredFindEntryIndex(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "deferred.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "a.txt", data: []byte("alpha")},
		{name: "b.txt", data: []byte("beta")},
		{name: "c.txt", data: []byte("gamma")},
	})

	cache := newZipArchiveCache(4)
	defer cache.closeAll()

	za, err := cache.get(zipPath, false, nil)
	if err != nil {
		t.Fatal(err)
	}

	// First lookup must scan linearly without allocating the exact map.
	got1 := za.findEntry("b.txt")
	if got1 == nil || got1.Name != "b.txt" {
		t.Fatalf("first findEntry(\"b.txt\") = %v, want b.txt", got1)
	}
	if za.indexed || za.exact != nil {
		t.Fatalf("expected first findEntry not to build exact index (indexed=%v exact=%v)", za.indexed, za.exact != nil)
	}

	// Second lookup builds the exact index map.
	got2 := za.findEntry("c.txt")
	if got2 == nil || got2.Name != "c.txt" {
		t.Fatalf("second findEntry(\"c.txt\") = %v, want c.txt", got2)
	}
	if !za.indexed || za.exact == nil {
		t.Fatalf("expected second findEntry to build exact index (indexed=%v exact=%v)", za.indexed, za.exact != nil)
	}
}

func TestZipCacheRefCountSurvivesEvictionUntilRelease(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "concurrent.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "a.txt", data: []byte("hello-refcount\n")},
		{name: "b.txt", data: []byte("world-refcount\n")},
	})

	cache := newGlobalZipArchiveCache(2, time.Minute)
	defer cache.closeAll()

	za, err := cache.acquire(zipPath, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	heldFile := za.file

	// Invalidate while a borrower still holds a reference: file must remain open.
	cache.invalidatePath(zipPath)
	if _, err := heldFile.Stat(); err != nil {
		t.Fatalf("expected file to stay open while referenced, got err=%v", err)
	}

	// Concurrent reads and findEntry calls on the held handle must succeed race-free.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		za.acquire()
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			defer za.release()
			name := "a.txt"
			if idx%2 == 1 {
				name = "b.txt"
			}
			f := za.findEntry(name)
			if f == nil {
				t.Errorf("missing entry %s", name)
				return
			}
			data, _, exceeded, err := readZipFileLimited(f, defaultZipMaxReadBytes)
			if err != nil || exceeded || len(data) == 0 {
				t.Errorf("read %s failed: len=%d exceeded=%v err=%v", name, len(data), exceeded, err)
			}
		}(i)
	}
	wg.Wait()

	// File must still remain open until the original borrower releases.
	if _, err := heldFile.Stat(); err != nil {
		t.Fatalf("expected file to stay open before final release, got err=%v", err)
	}
	za.release()
	if _, err := heldFile.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected evicted file to close after final release, got err=%v", err)
	}
}

func TestZipCacheIdleTTLExpiration(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "ttl.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "a.txt", data: []byte("ttl-data")},
	})

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cache := newGlobalZipArchiveCache(4, 10*time.Second)
	cache.now = func() time.Time { return now }
	defer cache.closeAll()

	za1, err := cache.acquire(zipPath, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	file1 := za1.file
	za1.release()

	// Advance past idleTTL; next acquire must evict & close file1 and reopen fresh.
	now = now.Add(15 * time.Second)
	za2, err := cache.acquire(zipPath, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer za2.release()

	if za2 == za1 {
		t.Fatalf("expected expired archive to be evicted and reopened")
	}
	if _, err := file1.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected expired handle file1 to be closed, got err=%v", err)
	}
}

func TestGlobalZipCacheInvalidatedOnShellTurnExit(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "shell_inv.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "ver.txt", data: []byte("v1\n")},
	})
	realPath, err := filepath.EvalSymlinks(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		globalZipArchiveCache.invalidatePath(realPath)
	})

	// Prime globalZipArchiveCache in a stateless read-only turn.
	res1 := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code:     `zip.read("shell_inv.zip", "ver.txt", 1, 1)`,
	})
	if res1.Error != "" || res1.Result != "v1" {
		t.Fatalf("prime turn failed: res=%v err=%q", res1.Result, res1.Error)
	}

	// Execute a shell command in the same workspace; exit cleanup must evict workspace entries.
	allowShell := true
	res2 := runCodeExec(ExecRequest{
		Cwd:        ws,
		AllowShell: &allowShell,
		Code:       `sh.run("true").ok`,
	})
	if res2.Error != "" || res2.Result != true {
		t.Fatalf("shell turn failed: res=%v err=%q", res2.Result, res2.Error)
	}

	globalZipArchiveCache.mu.Lock()
	idx := globalZipArchiveCache.indexOfLocked(realPath)
	globalZipArchiveCache.mu.Unlock()
	if idx >= 0 {
		t.Fatalf("expected shell-executed turn to invalidate workspace entry in globalZipArchiveCache")
	}
}

func makeCommentedZip(t *testing.T, path string, entryCount, commentLen int) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	zw := zip.NewWriter(f)
	comment := strings.Repeat("c", commentLen)
	for i := 0; i < entryCount; i++ {
		if _, err := zw.CreateHeader(&zip.FileHeader{
			Name:    fmt.Sprintf("e_%05d.txt", i),
			Comment: comment,
			Method:  zip.Store,
		}); err != nil {
			_ = zw.Close()
			_ = f.Close()
			t.Fatalf("create entry %d: %v", i, err)
		}
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		t.Fatalf("close zip writer: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close file: %v", err)
	}
}

func TestZipArchiveCacheCDByteBudgetAndVerifiable(t *testing.T) {
	ws := t.TempDir()
	// Create 3 archives each with ~60 KiB central directory (3 entries * 20 KiB comments).
	paths := make([]string, 3)
	for i := range paths {
		paths[i] = filepath.Join(ws, fmt.Sprintf("cd_%d.zip", i))
		makeCommentedZip(t, paths[i], 3, 20*1024)
	}

	cache := newZipArchiveCache(maxCachedZipArchives)
	defer cache.closeAll()
	// Cap total cached CD bytes to 140 KiB: fits 2 archives (~120 KiB), evicts LRU on the 3rd (~180 KiB).
	cache.maxCDBytes = 140 * 1024

	a0, err := cache.get(paths[0], false, nil)
	if err != nil {
		t.Fatal(err)
	}
	f0 := a0.file
	if !a0.cdVerifiable || a0.cdSize <= 60*1024 {
		t.Fatalf("expected verifiable archive with cdSize > 60 KiB, got verifiable=%v cdSize=%d", a0.cdVerifiable, a0.cdSize)
	}

	a1, err := cache.get(paths[1], false, nil)
	if err != nil {
		t.Fatal(err)
	}
	f1 := a1.file
	if len(cache.entries) != 2 || cache.totalCDBytes != a0.cdSize+a1.cdSize {
		t.Fatalf("expected 2 entries and totalCDBytes=%d, got len=%d total=%d", a0.cdSize+a1.cdSize, len(cache.entries), cache.totalCDBytes)
	}

	a2, err := cache.get(paths[2], false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(cache.entries) != 2 {
		t.Fatalf("expected byte budget eviction to keep 2 entries, got %d", len(cache.entries))
	}
	if cache.totalCDBytes > cache.maxCDBytes {
		t.Fatalf("totalCDBytes=%d exceeds maxCDBytes=%d", cache.totalCDBytes, cache.maxCDBytes)
	}
	if _, err := f0.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected LRU-evicted f0 to be closed, got %v", err)
	}
	if _, err := f1.Stat(); err != nil {
		t.Fatalf("expected f1 to remain open, got %v", err)
	}
	if a2.cdSize <= 0 || !a2.cdVerifiable {
		t.Fatalf("expected a2 cdVerifiable=true, got cdSize=%d cdVerifiable=%v", a2.cdSize, a2.cdVerifiable)
	}

	cache.closeAll()
	if cache.totalCDBytes != 0 {
		t.Fatalf("expected totalCDBytes=0 after closeAll, got %d", cache.totalCDBytes)
	}

	// Verify an archive with > 2 MiB CD (previously > old maxZipVerifyDirBytes) is verifiable and reused on verifyDisk.
	midZip := filepath.Join(ws, "mid_3mib_cd.zip")
	makeCommentedZip(t, midZip, 55, 50*1024) // ~2.75 MiB CD (under 8 MiB cap)
	cache2 := newZipArchiveCache(maxCachedZipArchives)
	defer cache2.closeAll()
	m1, err := cache2.get(midZip, true, nil)
	if err != nil {
		t.Fatalf("expected ~2.75 MiB CD archive to open, got %v", err)
	}
	if !m1.cdVerifiable {
		t.Fatalf("expected accepted ~2.75 MiB CD archive to have cdVerifiable=true")
	}
	m2, err := cache2.get(midZip, true, nil)
	if err != nil {
		t.Fatalf("second get failed: %v", err)
	}
	if m2 != m1 {
		t.Fatalf("expected verifyDisk cache hit without re-parsing for accepted ~2.75 MiB CD archive")
	}
}

func TestStatelessZipHeldBoundedLRU(t *testing.T) {
	ws := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	pinnedRoot, err := safepath.OpenRoot(realWS)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pinnedRoot.Close() }()

	const totalArchives = maxCachedZipArchives * 3 // 24 distinct archives > 8-FD cap
	paths := make([]string, totalArchives)
	for i := range paths {
		paths[i] = filepath.Join(realWS, fmt.Sprintf("many_%02d.zip", i))
		writeTestZip(t, paths[i], []zipTestEntry{
			{name: "f.txt", data: []byte(fmt.Sprintf("payload-%d\n", i))},
		})
	}
	t.Cleanup(func() {
		globalZipArchiveCache.invalidateRoot(realWS)
	})

	sb := &sandbox{
		root:       realWS,
		realRoot:   realWS,
		pinnedRoot: pinnedRoot,
		readOnly:   true,
		ledger:     newExecLedger(),
	}
	defer sb.releaseZipArchives()

	openedFiles := make([]*os.File, totalArchives)
	for i, p := range paths {
		za, err := sb.getZipArchive(p)
		if err != nil {
			t.Fatalf("getZipArchive(%d) failed: %v", i, err)
		}
		openedFiles[i] = za.file
		if len(sb.zipHeld) > maxCachedZipArchives {
			t.Fatalf("after archive %d: len(sb.zipHeld)=%d exceeds cap %d", i, len(sb.zipHeld), maxCachedZipArchives)
		}
		if sb.zipHeldCDBytes > maxCachedZipDirBytes {
			t.Fatalf("after archive %d: sb.zipHeldCDBytes=%d exceeds cap %d", i, sb.zipHeldCDBytes, maxCachedZipDirBytes)
		}
	}

	// Evicted early archives must already have their FDs closed BEFORE turn exit.
	for i := 0; i < totalArchives-maxCachedZipArchives; i++ {
		if _, err := openedFiles[i].Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("expected evicted archive %d FD to be closed mid-turn, got err=%v", i, err)
		}
	}
	// The most recent maxCachedZipArchives entries remain open while held.
	for i := totalArchives - maxCachedZipArchives; i < totalArchives; i++ {
		if _, err := openedFiles[i].Stat(); err != nil {
			t.Fatalf("expected recent archive %d FD to remain open, got err=%v", i, err)
		}
	}
}

func TestGlobalZipCacheHitRejectsIntermediateDirSymlinkSwap(t *testing.T) {
	ws := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	realOutside, err := filepath.EvalSymlinks(outside)
	if err != nil {
		t.Fatal(err)
	}

	subDir := filepath.Join(realWS, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(subDir, "secret.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "data.txt", data: []byte("top-secret\n")},
	})
	t.Cleanup(func() {
		globalZipArchiveCache.invalidateRoot(realWS)
	})

	pinnedRoot, err := safepath.OpenRoot(realWS)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pinnedRoot.Close() }()

	// Turn 1: prime globalZipArchiveCache with legitimate <ws>/sub/secret.zip.
	sb1 := &sandbox{
		root:       realWS,
		realRoot:   realWS,
		pinnedRoot: pinnedRoot,
		readOnly:   true,
		ledger:     newExecLedger(),
	}
	za1, err := sb1.getZipArchive(zipPath)
	if err != nil {
		t.Fatalf("prime getZipArchive failed: %v", err)
	}
	file1 := za1.file
	sb1.releaseZipArchives()

	// Move <ws>/sub outside the workspace (preserving the exact same inode!)
	// and replace <ws>/sub with a symlink pointing outside the workspace.
	movedSub := filepath.Join(realOutside, "sub")
	if err := os.Rename(subDir, movedSub); err != nil {
		t.Fatalf("rename sub outside workspace: %v", err)
	}
	if err := os.Symlink(movedSub, subDir); err != nil {
		t.Fatalf("symlink sub -> outside: %v", err)
	}

	// Turn 2: cache hit path MUST verify via pinned-root openat2/O_NOFOLLOW,
	// reject the intermediate directory symlink swap, evict the cached entry, and close file1.
	sb2 := &sandbox{
		root:       realWS,
		realRoot:   realWS,
		pinnedRoot: pinnedRoot,
		readOnly:   true,
		ledger:     newExecLedger(),
	}
	defer sb2.releaseZipArchives()

	if za2, err := sb2.getZipArchive(zipPath); err == nil {
		t.Fatalf("expected cache-hit containment check to reject intermediate dir symlink swap, got %+v", za2)
	}
	globalZipArchiveCache.mu.Lock()
	idx := globalZipArchiveCache.indexOfLocked(zipPath)
	globalZipArchiveCache.mu.Unlock()
	if idx >= 0 {
		t.Fatalf("expected rejected symlink-swapped archive to be evicted from globalZipArchiveCache")
	}
	if _, err := file1.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("expected evicted handle file1 to be closed, got err=%v", err)
	}
}

func TestZipCacheActiveBackgroundTTLEviction(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "active_ttl.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "a.txt", data: []byte("active-ttl-data")},
	})

	cache := newGlobalZipArchiveCache(4, 40*time.Millisecond)
	defer cache.closeAll()

	za, err := cache.acquire(zipPath, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	file1 := za.file
	za.release()

	// Without making any further cache calls, the background timer must evict
	// the idle entry and close its file descriptor.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := file1.Stat(); errors.Is(err, os.ErrClosed) {
			cache.mu.Lock()
			n := len(cache.entries)
			cache.mu.Unlock()
			if n != 0 {
				t.Fatalf("expected 0 entries after active TTL sweep, got %d", n)
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for active background TTL sweeper to close idle archive FD")
}

func TestEmptyRootInvalidateDoesNotWipeOtherWorkspaces(t *testing.T) {
	ws := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(realWS, "other_ws.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "k.txt", data: []byte("keep-me\n")},
	})
	t.Cleanup(func() {
		globalZipArchiveCache.invalidateRoot(realWS)
	})

	res := runCodeExec(ExecRequest{
		Cwd:      realWS,
		ReadOnly: true,
		Code:     `zip.read("other_ws.zip", "k.txt", 1, 1)`,
	})
	if res.Error != "" || res.Result != "keep-me" {
		t.Fatalf("prime failed: res=%v err=%q", res.Result, res.Error)
	}

	emptySB := &sandbox{}
	emptySB.invalidateGlobalZipCache()
	emptySB.closeZipCache()

	globalZipArchiveCache.mu.Lock()
	idx := globalZipArchiveCache.indexOfLocked(zipPath)
	var cachedFile *os.File
	if idx >= 0 {
		cachedFile = globalZipArchiveCache.entries[idx].file
	}
	globalZipArchiveCache.mu.Unlock()
	if idx < 0 || cachedFile == nil {
		t.Fatalf("empty-root sandbox invalidation wiped unrelated workspace archive from globalZipArchiveCache")
	}
	if _, err := cachedFile.Stat(); err != nil {
		t.Fatalf("expected unrelated workspace archive FD to remain open, got err=%v", err)
	}
}

func TestGlobalZipCacheStatelessHitEnforcesLedgerQuota(t *testing.T) {
	ws := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(realWS, "quota_global.zip")
	makeCommentedZip(t, zipPath, 10, 12*1024) // ~120 KiB CD
	t.Cleanup(func() {
		globalZipArchiveCache.invalidateRoot(realWS)
	})

	pinnedRoot, err := safepath.OpenRoot(realWS)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pinnedRoot.Close() }()

	// Turn 1: prime globalZipArchiveCache (cache miss charges cdSize).
	sb1 := &sandbox{
		root:       realWS,
		realRoot:   realWS,
		pinnedRoot: pinnedRoot,
		readOnly:   true,
		ledger:     newExecLedger(),
	}
	za1, err := sb1.getZipArchive(zipPath)
	if err != nil {
		t.Fatalf("turn 1 getZipArchive failed: %v", err)
	}
	cdSize := za1.cdSize
	if cdSize <= 100*1024 {
		t.Fatalf("expected cdSize > 100 KiB, got %d", cdSize)
	}
	sb1.releaseZipArchives()

	// Turn 2: stateless cache hit with only 1024B remaining must fail quota without evicting entry.
	sb2 := &sandbox{
		root:       realWS,
		realRoot:   realWS,
		pinnedRoot: pinnedRoot,
		readOnly:   true,
		ledger:     newExecLedger(),
	}
	defer sb2.releaseZipArchives()
	if err := sb2.ledger.recordReadBytes(maxReadBytesPerExec - 1024); err != nil {
		t.Fatal(err)
	}
	if _, err := sb2.getZipArchive(zipPath); err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
		t.Fatalf("expected quota error on global cache hit with 1024B remaining, got: %v", err)
	}
	if rem := sb2.ledger.remainingReadBytes(); rem != 1024 {
		t.Fatalf("expected pre-check rejection to preserve 1024B remaining, got %d", rem)
	}

	// Turn 3: stateless cache hit with sufficient budget reuses za1 and charges cdSize.
	sb3 := &sandbox{
		root:       realWS,
		realRoot:   realWS,
		pinnedRoot: pinnedRoot,
		readOnly:   true,
		ledger:     newExecLedger(),
	}
	defer sb3.releaseZipArchives()
	za3, err := sb3.getZipArchive(zipPath)
	if err != nil {
		t.Fatalf("turn 3 getZipArchive failed: %v", err)
	}
	if za3 != za1 {
		t.Fatalf("expected turn 3 to reuse cached entry za1=%p, got za3=%p", za1, za3)
	}
	charged := maxReadBytesPerExec - sb3.ledger.remainingReadBytes()
	if charged != cdSize {
		t.Fatalf("expected turn 3 global cache hit to charge cdSize=%d, got %d", cdSize, charged)
	}
}
