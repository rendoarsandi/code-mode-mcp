package main

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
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
		cdOff, cdSize, eocdOff, ok := findZipEOCD(f, size)
		if !ok {
			t.Fatalf("expected standard EOCD to be found")
		}
		if cdOff <= 0 || cdSize <= 0 || eocdOff != size-22 || cdOff+cdSize != eocdOff {
			t.Fatalf("unexpected EOCD geometry: cdOff=%d cdSize=%d eocdOff=%d size=%d", cdOff, cdSize, eocdOff, size)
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
		cdOff, cdSize, eocdOff, ok := findZipEOCD(f, size)
		if !ok {
			t.Fatalf("expected EOCD with 2500-byte comment to be found via fallback scan")
		}
		wantEOCDOff := size - 22 - int64(len(comment))
		if eocdOff != wantEOCDOff {
			t.Fatalf("eocdOffset=%d, want %d", eocdOff, wantEOCDOff)
		}
		if cdOff <= 0 || cdSize <= 0 || cdOff+cdSize != eocdOff {
			t.Fatalf("unexpected CD bounds: cdOff=%d cdSize=%d eocdOff=%d", cdOff, cdSize, eocdOff)
		}
	})

	t.Run("valid_zip64_headers", func(t *testing.T) {
		cases := []struct {
			name         string
			eocdCDOffset uint32
			eocdCDSize   uint32
		}{
			{"both_sentinel", 0xffffffff, 0xffffffff},
			{"offset_sentinel_only", 0xffffffff, 16},
			{"size_sentinel_only", 12, 0xffffffff},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw, wantEOCDOff := buildSyntheticZip64Image(
					12, 32,
					tc.eocdCDOffset, tc.eocdCDSize,
					validLocSig, validZ64Sig,
					nil, nil,
				)
				f, size := writeTempBytes(t, tc.name+".zip", raw)
				cdOff, cdSize, eocdOff, ok := findZipEOCD(f, size)
				if !ok {
					t.Fatalf("expected valid ZIP64 EOCD to succeed")
				}
				if cdOff != 12 || cdSize != 32 || eocdOff != wantEOCDOff {
					t.Fatalf("got (cdOff=%d, cdSize=%d, eocdOff=%d), want (12, 32, %d)", cdOff, cdSize, eocdOff, wantEOCDOff)
				}
			})
		}
	})

	t.Run("invalid_and_oob_cases", func(t *testing.T) {
		if _, _, _, ok := findZipEOCD(nil, 100); ok {
			t.Fatalf("expected nil file to fail")
		}
		shortF, shortSize := writeTempBytes(t, "short.bin", []byte("too short"))
		if _, _, _, ok := findZipEOCD(shortF, shortSize); ok {
			t.Fatalf("expected file shorter than minEOCDLen to fail")
		}
		noSigF, noSigSize := writeTempBytes(t, "nosig.bin", bytes.Repeat([]byte("A"), 128))
		if _, _, _, ok := findZipEOCD(noSigF, noSigSize); ok {
			t.Fatalf("expected file without EOCD signature to fail")
		}

		// Standard EOCD whose cdOffset + cdSize exceeds eocdOffset.
		badBounds := make([]byte, 64)
		eoc := badBounds[64-22:]
		copy(eoc[0:4], []byte{0x50, 0x4b, 0x05, 0x06})
		binary.LittleEndian.PutUint32(eoc[12:16], 30) // cdSize
		binary.LittleEndian.PutUint32(eoc[16:20], 20) // cdOffset -> 20+30=50 > eocdOffset(42)
		badBoundsF, badBoundsSize := writeTempBytes(t, "oob_std.bin", badBounds)
		if _, _, _, ok := findZipEOCD(badBoundsF, badBoundsSize); ok {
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
		if _, _, _, ok := findZipEOCD(z64OOBF, z64OOBSize); ok {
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
		f, size := writeTempBytes(t, "valid_z64.zip", raw)
		cdOff, cdSize, ok := resolveZip64EOCD(f, size, eocdOff)
		if !ok || cdOff != 16 || cdSize != 40 {
			t.Fatalf("got (cdOff=%d, cdSize=%d, ok=%v), want (16, 40, true)", cdOff, cdSize, ok)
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
		if _, _, ok := resolveZip64EOCD(f, size, eocdOff); ok {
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
		if _, _, ok := resolveZip64EOCD(f, size, eocdOff); ok {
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

		if _, _, ok := resolveZip64EOCD(nil, size, eocdOff); ok {
			t.Fatalf("expected nil file to fail")
		}
		if _, _, ok := resolveZip64EOCD(f, -1, eocdOff); ok {
			t.Fatalf("expected negative size to fail")
		}
		if _, _, ok := resolveZip64EOCD(f, size, 19); ok {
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
		if _, _, ok := resolveZip64EOCD(fPast, sizePast, eocdPast); ok {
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
		if _, _, ok := resolveZip64EOCD(fOverlap, sizeOverlap, eocdOverlap); ok {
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
		if _, _, ok := resolveZip64EOCD(fBigSize, sizeBigSize, eocdBigSize); ok {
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
		if _, _, ok := resolveZip64EOCD(fBigOff, sizeBigOff, eocdBigOff); ok {
			t.Fatalf("expected cdOffU > size to fail")
		}
	})
}
