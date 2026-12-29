package main

import (
	"io"
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"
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
		cdOff, cdSize, eocdOff, cdEntries, ok, err := findZipEOCD(f, size, nil)
		if err != nil || !ok {
			t.Fatalf("expected standard EOCD to be found, ok=%v err=%v", ok, err)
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
		cdOff, cdSize, eocdOff, cdEntries, ok, err := findZipEOCD(f, size, nil)
		if err != nil || !ok {
			t.Fatalf("expected EOCD with 2500-byte comment to be found via fallback scan, ok=%v err=%v", ok, err)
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
			name            string
			eocdDiskNbr     uint16
			eocdDirDiskNbr  uint16
			eocdDiskRecords uint16
			eocdEntries     uint16
			eocdCDOffset    uint32
			eocdCDSize      uint32
			z64Entries      uint64
		}{
			{"both_sentinel", 0, 0, 0, 0xffff, 0xffffffff, 0xffffffff, 75_000},
			{"offset_sentinel_only", 0, 0, 0, 10, 0xffffffff, 16, 10},
			{"size_sentinel_only", 0, 0, 0, 10, 12, 0xffffffff, 10},
			{"size_16bit_sentinel_only", 0, 0, 0, 10, 12, 0xffff, 10},
			{"entries_16bit_sentinel_only", 0, 0, 0, 0xffff, 12, 32, 70_000},
			{"disk_nbr_sentinel_only", 0xffff, 0, 0, 10, 12, 32, 65_000},
			{"dir_disk_nbr_sentinel_only", 0, 0xffff, 0, 10, 12, 32, 65_001},
			{"disk_records_sentinel_only", 0, 0, 0xffff, 10, 12, 32, 65_002},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw, wantEOCDOff := buildSyntheticZip64Image(
					12, 32,
					tc.eocdCDOffset, tc.eocdCDSize,
					validLocSig, validZ64Sig,
					nil, nil,
				)
				// Patch standard EOCD 16-bit sentinel fields and ZIP64 EOCD total entries (offset 32..40).
				binary.LittleEndian.PutUint16(raw[wantEOCDOff+4:wantEOCDOff+6], tc.eocdDiskNbr)
				binary.LittleEndian.PutUint16(raw[wantEOCDOff+6:wantEOCDOff+8], tc.eocdDirDiskNbr)
				binary.LittleEndian.PutUint16(raw[wantEOCDOff+8:wantEOCDOff+10], tc.eocdDiskRecords)
				binary.LittleEndian.PutUint16(raw[wantEOCDOff+10:wantEOCDOff+12], tc.eocdEntries)
				binary.LittleEndian.PutUint64(raw[64+32:64+40], tc.z64Entries)

				f, size := writeTempBytes(t, tc.name+".zip", raw)
				cdOff, cdSize, eocdOff, cdEntries, ok, err := findZipEOCD(f, size, nil)
				if err != nil || !ok {
					t.Fatalf("expected valid ZIP64 EOCD to succeed, ok=%v err=%v", ok, err)
				}
				if cdOff != 12 || cdSize != 32 || eocdOff != wantEOCDOff || cdEntries != tc.z64Entries {
					t.Fatalf("got (cdOff=%d, cdSize=%d, eocdOff=%d, cdEntries=%d), want (12, 32, %d, %d)",
						cdOff, cdSize, eocdOff, cdEntries, wantEOCDOff, tc.z64Entries)
				}
			})
		}

		// Valid non-ZIP64 archive with cdSize == 0xffff and NO ZIP64 locator must preserve standard EOCD.
		t.Run("size_16bit_without_locator_preserves_standard_eocd", func(t *testing.T) {
			const (
				cdOffVal  = 16
				cdSizeVal = 0xffff
				eocdLen   = 22
			)
			raw := make([]byte, cdOffVal+cdSizeVal+eocdLen)
			eoc := raw[cdOffVal+cdSizeVal:]
			copy(eoc[0:4], []byte{0x50, 0x4b, 0x05, 0x06})
			binary.LittleEndian.PutUint16(eoc[10:12], 5)
			binary.LittleEndian.PutUint32(eoc[12:16], cdSizeVal)
			binary.LittleEndian.PutUint32(eoc[16:20], cdOffVal)

			f, size := writeTempBytes(t, "non_zip64_ffff_cdsize.zip", raw)
			cdOff, cdSize, eocdOff, cdEntries, ok, err := findZipEOCD(f, size, nil)
			if err != nil || !ok {
				t.Fatalf("expected non-ZIP64 archive with cdSize=0xffff and no locator to succeed, ok=%v err=%v", ok, err)
			}
			if cdOff != cdOffVal || cdSize != cdSizeVal || eocdOff != cdOffVal+cdSizeVal || cdEntries != 5 {
				t.Fatalf("got (cdOff=%d, cdSize=%d, eocdOff=%d, cdEntries=%d), want (%d, %d, %d, 5)",
					cdOff, cdSize, eocdOff, cdEntries, cdOffVal, cdSizeVal, cdOffVal+cdSizeVal)
			}
		})
	})

	t.Run("trailing_bytes_and_embedded_eocd_alignment", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.Create("hello.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("world")); err != nil {
			t.Fatal(err)
		}
		if err := zw.SetComment("legit-comment"); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		baseBytes := buf.Bytes()
		origEOCDOff := int64(len(baseBytes) - 22 - len("legit-comment"))
		origCDOff := int64(binary.LittleEndian.Uint32(baseBytes[origEOCDOff+16 : origEOCDOff+20]))
		origCDSize := int64(binary.LittleEndian.Uint32(baseBytes[origEOCDOff+12 : origEOCDOff+16]))

		// 1. Valid archive with trailing bytes after its EOCD comment must be accepted with the same cdOffset.
		withTrailing := append(append([]byte(nil), baseBytes...), []byte("TRAILING-BYTES-1234")...)
		fTrail, sizeTrail := writeTempBytes(t, "trailing.zip", withTrailing)
		cdOff, cdSize, eocdOff, cdEntries, ok, err := findZipEOCD(fTrail, sizeTrail, nil)
		if err != nil || !ok {
			t.Fatalf("expected archive with trailing bytes after comment to succeed")
		}
		if cdOff != origCDOff || cdSize != origCDSize || eocdOff != origEOCDOff || cdEntries != 1 {
			t.Fatalf("got (cdOff=%d, cdSize=%d, eocdOff=%d, cdEntries=%d), want (%d, %d, %d, 1)",
				cdOff, cdSize, eocdOff, cdEntries, origCDOff, origCDSize, origEOCDOff)
		}

		// 2. Outer EOCD comment containing an inner EOCD with inflated cdEntries and trailing bytes:
		// findZipEOCD must select the inner EOCD, matching archive/zip.findSignatureInBlock.
		innerEOCD := make([]byte, 22)
		copy(innerEOCD[0:4], []byte{0x50, 0x4b, 0x05, 0x06})
		binary.LittleEndian.PutUint16(innerEOCD[8:10], 60_000)
		binary.LittleEndian.PutUint16(innerEOCD[10:12], 60_000)
		binary.LittleEndian.PutUint32(innerEOCD[12:16], uint32(origCDSize))
		binary.LittleEndian.PutUint32(innerEOCD[16:20], uint32(origCDOff))
		binary.LittleEndian.PutUint16(innerEOCD[20:22], 0) // 0-byte inner comment; followed by trailing bytes

		outerComment := append(append([]byte("prefix"), innerEOCD...), []byte("trailing")...)
		var outerBuf bytes.Buffer
		outerBuf.Write(baseBytes[:origEOCDOff+20])
		var outerCommentLen [2]byte
		binary.LittleEndian.PutUint16(outerCommentLen[:], uint16(len(outerComment)))
		outerBuf.Write(outerCommentLen[:])
		outerBuf.Write(outerComment)

		wantInnerOff := origEOCDOff + 22 + int64(len("prefix"))
		fEmbed, sizeEmbed := writeTempBytes(t, "embedded_eocd.zip", outerBuf.Bytes())
		cdOff, cdSize, eocdOff, cdEntries, ok, err = findZipEOCD(fEmbed, sizeEmbed, nil)
		if err != nil || !ok {
			t.Fatalf("expected embedded EOCD with trailing bytes to be selected")
		}
		if eocdOff != wantInnerOff || cdEntries != 60_000 {
			t.Fatalf("got (eocdOff=%d, cdEntries=%d), want (%d, 60000)", eocdOff, cdEntries, wantInnerOff)
		}

		// 3. Outer EOCD comment containing a truncated inner EOCD (commentLen past EOF) must fail closed,
		// matching archive/zip.findSignatureInBlock returning -1.
		truncInner := make([]byte, 22)
		copy(truncInner[0:4], []byte{0x50, 0x4b, 0x05, 0x06})
		binary.LittleEndian.PutUint16(truncInner[20:22], 500) // exceeds remaining bytes before EOF
		var truncBuf bytes.Buffer
		truncBuf.Write(baseBytes[:origEOCDOff+20])
		var truncOuterLen [2]byte
		binary.LittleEndian.PutUint16(truncOuterLen[:], uint16(len(truncInner)))
		truncBuf.Write(truncOuterLen[:])
		truncBuf.Write(truncInner)

		fTrunc, sizeTrunc := writeTempBytes(t, "truncated_inner_eocd.zip", truncBuf.Bytes())
		if _, _, _, _, ok, err := findZipEOCD(fTrunc, sizeTrunc, nil); err != nil || ok {
			t.Fatalf("expected truncated inner EOCD comment to fail closed")
		}
	})

	t.Run("fail_closed_on_invalid_zip64_locator", func(t *testing.T) {
		sentinels := []struct {
			name        string
			patchOffset int64
			val16       uint16
			val32       uint32
			is32        bool
		}{
			{"cdSize_0xffff", 12, 0, 0xffff, true},
			{"cdEntries_0xffff", 10, 0xffff, 0, false},
			{"diskNbr_0xffff", 4, 0xffff, 0, false},
			{"dirDiskNbr_0xffff", 6, 0xffff, 0, false},
			{"diskRecords_0xffff", 8, 0xffff, 0, false},
		}
		for _, tc := range sentinels {
			t.Run(tc.name+"_z64_in_comment", func(t *testing.T) {
				// Place a valid-looking ZIP64 EOCD inside the standard EOCD comment (after eocdOffset+22),
				// and point the ZIP64 locator at eocdOffset-20 to it.
				z64Record := make([]byte, 56)
				copy(z64Record[0:4], validZ64Sig[:])
				binary.LittleEndian.PutUint64(z64Record[4:12], 56-12)
				binary.LittleEndian.PutUint64(z64Record[32:40], 500_000_000)
				binary.LittleEndian.PutUint64(z64Record[40:48], 32)
				binary.LittleEndian.PutUint64(z64Record[48:56], 0)

				// Ensure file is large enough so standard EOCD values (cdOff=0, cdSize=0xffff) would otherwise pass bounds.
				const prefixLen = 0x10000
				const locLen = 20
				const eocdLen = 22
				eocdOff := prefixLen + locLen
				z64InCommentOff := uint64(eocdOff + eocdLen)

				raw := make([]byte, eocdOff+eocdLen+len(z64Record))
				// Locator at eocdOff - 20 pointing into the EOCD comment.
				loc := raw[eocdOff-locLen : eocdOff]
				copy(loc[0:4], validLocSig[:])
				binary.LittleEndian.PutUint32(loc[4:8], 0)
				binary.LittleEndian.PutUint64(loc[8:16], z64InCommentOff)
				binary.LittleEndian.PutUint32(loc[16:20], 1)

				// Standard EOCD
				eoc := raw[eocdOff : eocdOff+eocdLen]
				copy(eoc[0:4], []byte{0x50, 0x4b, 0x05, 0x06})
				binary.LittleEndian.PutUint16(eoc[10:12], 1)
				binary.LittleEndian.PutUint32(eoc[12:16], 32)
				binary.LittleEndian.PutUint32(eoc[16:20], 0)
				binary.LittleEndian.PutUint16(eoc[20:22], uint16(len(z64Record)))
				if tc.is32 {
					binary.LittleEndian.PutUint32(eoc[tc.patchOffset:tc.patchOffset+4], tc.val32)
				} else {
					binary.LittleEndian.PutUint16(eoc[tc.patchOffset:tc.patchOffset+2], tc.val16)
				}
				copy(raw[eocdOff+eocdLen:], z64Record)

				f, size := writeTempBytes(t, tc.name+"_in_comment.zip", raw)
				if _, _, _, _, ok, err := findZipEOCD(f, size, nil); err != nil || ok {
					t.Fatalf("expected %s with out-of-order ZIP64 locator pointing into comment to fail closed", tc.name)
				}
			})
		}
	})

	t.Run("invalid_and_oob_cases", func(t *testing.T) {
		if _, _, _, _, ok, err := findZipEOCD(nil, 100, nil); ok || err != nil {
			t.Fatalf("expected nil file to fail without error, ok=%v err=%v", ok, err)
		}
		shortF, shortSize := writeTempBytes(t, "short.bin", []byte("too short"))
		if _, _, _, _, ok, err := findZipEOCD(shortF, shortSize, nil); ok || err != nil {
			t.Fatalf("expected file shorter than minEOCDLen to fail without error, ok=%v err=%v", ok, err)
		}
		noSigF, noSigSize := writeTempBytes(t, "nosig.bin", bytes.Repeat([]byte("A"), 128))
		if _, _, _, _, ok, err := findZipEOCD(noSigF, noSigSize, nil); ok || err != nil {
			t.Fatalf("expected file without EOCD signature to fail without error, ok=%v err=%v", ok, err)
		}

		// Standard EOCD whose cdOffset + cdSize exceeds eocdOffset.
		badBounds := make([]byte, 64)
		eoc := badBounds[64-22:]
		copy(eoc[0:4], []byte{0x50, 0x4b, 0x05, 0x06})
		binary.LittleEndian.PutUint32(eoc[12:16], 30) // cdSize
		binary.LittleEndian.PutUint32(eoc[16:20], 20) // cdOffset -> 20+30=50 > eocdOffset(42)
		badBoundsF, badBoundsSize := writeTempBytes(t, "oob_std.bin", badBounds)
		if _, _, _, _, ok, err := findZipEOCD(badBoundsF, badBoundsSize, nil); ok || err != nil {
			t.Fatalf("expected EOCD with cdOffset+cdSize > eocdOffset to fail without error, ok=%v err=%v", ok, err)
		}

		// ZIP64 with cdOffset+cdSize > eocdOffset (passes resolveZip64EOCD size check, caught by findZipEOCD bounds check).
		rawZ64OOB, _ := buildSyntheticZip64Image(
			100, 60,
			0xffffffff, 0xffffffff,
			validLocSig, validZ64Sig,
			nil, nil,
		)
		z64OOBF, z64OOBSize := writeTempBytes(t, "oob_z64.bin", rawZ64OOB)
		if _, _, _, _, ok, err := findZipEOCD(z64OOBF, z64OOBSize, nil); ok || err != nil {
			t.Fatalf("expected ZIP64 with cdOffset+cdSize > eocdOffset to fail without error, ok=%v err=%v", ok, err)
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
		cdOff, cdSize, cdEntries, ok, err := resolveZip64EOCD(f, size, eocdOff, nil)
		if err != nil || !ok || cdOff != 16 || cdSize != 40 || cdEntries != 42 {
			t.Fatalf("got (cdOff=%d, cdSize=%d, cdEntries=%d, ok=%v, err=%v), want (16, 40, 42, true, nil)", cdOff, cdSize, cdEntries, ok, err)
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
		if _, _, _, ok, err := resolveZip64EOCD(f, size, eocdOff, nil); ok || err != nil {
			t.Fatalf("expected bad ZIP64 locator signature to fail without error, ok=%v err=%v", ok, err)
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
		if _, _, _, ok, err := resolveZip64EOCD(f, size, eocdOff, nil); ok || err != nil {
			t.Fatalf("expected bad ZIP64 EOCD signature to fail without error, ok=%v err=%v", ok, err)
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

		if _, _, _, ok, err := resolveZip64EOCD(nil, size, eocdOff, nil); ok || err != nil {
			t.Fatalf("expected nil file to fail without error, ok=%v err=%v", ok, err)
		}
		if _, _, _, ok, err := resolveZip64EOCD(f, -1, eocdOff, nil); ok || err != nil {
			t.Fatalf("expected negative size to fail without error, ok=%v err=%v", ok, err)
		}
		if _, _, _, ok, err := resolveZip64EOCD(f, size, 19, nil); ok || err != nil {
			t.Fatalf("expected eocdOffset < zip64LocatorLen to fail without error, ok=%v err=%v", ok, err)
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
		if _, _, _, ok, err := resolveZip64EOCD(fPast, sizePast, eocdPast, nil); ok || err != nil {
			t.Fatalf("expected z64Off past locator start to fail without error, ok=%v err=%v", ok, err)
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
		if _, _, _, ok, err := resolveZip64EOCD(fOverlap, sizeOverlap, eocdOverlap, nil); ok || err != nil {
			t.Fatalf("expected z64 record overlapping locator to fail without error, ok=%v err=%v", ok, err)
		}

		// cdSizeU > size
		rawBigSize, eocdBigSize := buildSyntheticZip64Image(
			16, 1<<40,
			0xffffffff, 0xffffffff,
			validLocSig, validZ64Sig,
			nil, nil,
		)
		fBigSize, sizeBigSize := writeTempBytes(t, "z64_big_cdsize.zip", rawBigSize)
		if _, _, _, ok, err := resolveZip64EOCD(fBigSize, sizeBigSize, eocdBigSize, nil); ok || err != nil {
			t.Fatalf("expected cdSizeU > size to fail without error, ok=%v err=%v", ok, err)
		}

		// cdOffU > size
		rawBigOff, eocdBigOff := buildSyntheticZip64Image(
			1<<40, 16,
			0xffffffff, 0xffffffff,
			validLocSig, validZ64Sig,
			nil, nil,
		)
		fBigOff, sizeBigOff := writeTempBytes(t, "z64_big_cdoff.zip", rawBigOff)
		if _, _, _, ok, err := resolveZip64EOCD(fBigOff, sizeBigOff, eocdBigOff, nil); ok || err != nil {
			t.Fatalf("expected cdOffU > size to fail without error, ok=%v err=%v", ok, err)
		}
	})
}

func TestFindZipEOCDQuotaAccountingAndRejection(t *testing.T) {
	t.Run("non_zip_charges_tail_and_fallback", func(t *testing.T) {
		f, size := writeTempBytes(t, "nonzip.bin", bytes.Repeat([]byte("X"), 66*1024))

		ledger := newExecLedger()
		_, _, _, _, ok, err := findZipEOCD(f, size, ledger)
		if err != nil || ok {
			t.Fatalf("expected non-ZIP to return ok=false err=nil, got ok=%v err=%v", ok, err)
		}
		wantCharged := int64(1024 + maxZipEOCDSearchLen)
		if got := maxReadBytesPerExec - ledger.remainingReadBytes(); got != wantCharged {
			t.Fatalf("charged=%d, want %d", got, wantCharged)
		}

		// Reject before fast-tail ReadAt when remaining budget < 1024.
		lowTail := newExecLedger()
		if err := lowTail.recordReadBytes(maxReadBytesPerExec - 1023); err != nil {
			t.Fatal(err)
		}
		_, _, _, _, ok, err = findZipEOCD(f, size, lowTail)
		if !errors.Is(err, errReadQuotaExceeded) || ok {
			t.Fatalf("expected errReadQuotaExceeded before fast-tail read, got ok=%v err=%v", ok, err)
		}
		if rem := lowTail.remainingReadBytes(); rem != 1023 {
			t.Fatalf("expected pre-read rejection to preserve 1023 remaining bytes, got %d", rem)
		}

		// Charge fast-tail (1024B), then reject before fallback ReadAt when remaining < maxZipEOCDSearchLen.
		lowFallback := newExecLedger()
		if err := lowFallback.recordReadBytes(maxReadBytesPerExec - 2000); err != nil {
			t.Fatal(err)
		}
		_, _, _, _, ok, err = findZipEOCD(f, size, lowFallback)
		if !errors.Is(err, errReadQuotaExceeded) || ok {
			t.Fatalf("expected errReadQuotaExceeded before fallback read, got ok=%v err=%v", ok, err)
		}
		if rem := lowFallback.remainingReadBytes(); rem != 2000-1024 {
			t.Fatalf("expected remaining=%d after fast-tail charge + fallback pre-check rejection, got %d", 2000-1024, rem)
		}
	})

	t.Run("zip64_probe_charges_and_rejects_before_each_read", func(t *testing.T) {
		validLocSig := [4]byte{0x50, 0x4b, 0x06, 0x07}
		validZ64Sig := [4]byte{0x50, 0x4b, 0x06, 0x06}
		raw, wantEOCDOff := buildSyntheticZip64Image(12, 32, 12, 32, validLocSig, validZ64Sig, nil, nil)
		binary.LittleEndian.PutUint16(raw[wantEOCDOff+10:wantEOCDOff+12], 0xffff)
		binary.LittleEndian.PutUint64(raw[64+32:64+40], 70_000)

		f, size := writeTempBytes(t, "z64_quota.zip", raw)
		tailRead := min(size, int64(1024))

		// Full budget charges tail + 4 (hasZip64Locator) + 20 (locator) + 56 (ZIP64 EOCD).
		full := newExecLedger()
		cdOff, cdSize, eocdOff, cdEntries, ok, err := findZipEOCD(f, size, full)
		if err != nil || !ok || cdOff != 12 || cdSize != 32 || eocdOff != wantEOCDOff || cdEntries != 70_000 {
			t.Fatalf("unexpected ZIP64 result: cdOff=%d cdSize=%d eocdOff=%d cdEntries=%d ok=%v err=%v", cdOff, cdSize, eocdOff, cdEntries, ok, err)
		}
		if got, want := maxReadBytesPerExec-full.remainingReadBytes(), tailRead+4+20+56; got != want {
			t.Fatalf("ZIP64 probe charged %d bytes, want %d", got, want)
		}

		// 1 byte short of hasZip64Locator (4B): charges tail only, preserves 3B.
		shortLocCheck := newExecLedger()
		if err := shortLocCheck.recordReadBytes(maxReadBytesPerExec - (tailRead + 3)); err != nil {
			t.Fatal(err)
		}
		if _, _, _, _, _, err := findZipEOCD(f, size, shortLocCheck); !errors.Is(err, errReadQuotaExceeded) {
			t.Fatalf("expected quota error before hasZip64Locator read, got %v", err)
		}
		if rem := shortLocCheck.remainingReadBytes(); rem != 3 {
			t.Fatalf("remaining=%d, want 3", rem)
		}

		// 1 byte short of resolveZip64EOCD locator read (20B): charges tail+4, preserves 19B.
		shortLoc := newExecLedger()
		if err := shortLoc.recordReadBytes(maxReadBytesPerExec - (tailRead + 4 + 19)); err != nil {
			t.Fatal(err)
		}
		if _, _, _, _, _, err := findZipEOCD(f, size, shortLoc); !errors.Is(err, errReadQuotaExceeded) {
			t.Fatalf("expected quota error before ZIP64 locator read, got %v", err)
		}
		if rem := shortLoc.remainingReadBytes(); rem != 19 {
			t.Fatalf("remaining=%d, want 19", rem)
		}

		// 1 byte short of resolveZip64EOCD record read (56B): charges tail+4+20, preserves 55B.
		shortRec := newExecLedger()
		if err := shortRec.recordReadBytes(maxReadBytesPerExec - (tailRead + 4 + 20 + 55)); err != nil {
			t.Fatal(err)
		}
		if _, _, _, _, _, err := findZipEOCD(f, size, shortRec); !errors.Is(err, errReadQuotaExceeded) {
			t.Fatalf("expected quota error before ZIP64 EOCD read, got %v", err)
		}
		if rem := shortRec.remainingReadBytes(); rem != 55 {
			t.Fatalf("remaining=%d, want 55", rem)
		}
	})

	t.Run("openZipReaderWith_returns_quota_error_not_ErrFormat", func(t *testing.T) {
		ws := t.TempDir()
		p := filepath.Join(ws, "nonzip.bin")
		if err := os.WriteFile(p, bytes.Repeat([]byte("Z"), 66*1024), 0o600); err != nil {
			t.Fatal(err)
		}
		ledger := newExecLedger()
		if err := ledger.recordReadBytes(maxReadBytesPerExec - 512); err != nil {
			t.Fatal(err)
		}
		_, _, _, _, _, err := openZipReader(p, ledger)
		if !errors.Is(err, errReadQuotaExceeded) {
			t.Fatalf("expected errReadQuotaExceeded from openZipReader, got %v", err)
		}
		if errors.Is(err, zip.ErrFormat) {
			t.Fatalf("expected quota error rather than zip.ErrFormat")
		}
		if rem := ledger.remainingReadBytes(); rem != 512 {
			t.Fatalf("expected 512 remaining bytes preserved, got %d", rem)
		}
	})
}

func TestFindZipEOCDFallbackBufferPoolReuse(t *testing.T) {
	f, size := writeTempBytes(t, "nonzip_pool.bin", bytes.Repeat([]byte("P"), 66*1024))

	// Warm up pool with one fallback scan.
	if _, _, _, _, ok, err := findZipEOCD(f, size, nil); ok || err != nil {
		t.Fatalf("warmup failed: ok=%v err=%v", ok, err)
	}

	raceEnabled := false
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "-race" && s.Value == "true" {
				raceEnabled = true
				break
			}
		}
	}

	if !raceEnabled {
		allocs := testing.AllocsPerRun(50, func() {
			_, _, _, _, ok, err := findZipEOCD(f, size, nil)
			if ok || err != nil {
				t.Fatalf("unexpected result: ok=%v err=%v", ok, err)
			}
		})
		if allocs > 0 {
			t.Fatalf("expected 0 heap allocations per steady-state fallback EOCD scan, got %.2f", allocs)
		}
		return
	}

	// Under -race, Go's sync.Pool intentionally drops a fraction of items and instruments stack buffers,
	// so verify total allocations over 50 scans stay well below unpooled 50 * 65,557 bytes.
	const runs = 50
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		if _, _, _, _, ok, err := findZipEOCD(f, size, nil); ok || err != nil {
			t.Fatalf("unexpected result: ok=%v err=%v", ok, err)
		}
	}
	runtime.ReadMemStats(&after)
	if delta := after.TotalAlloc - before.TotalAlloc; delta >= uint64(runs*maxZipEOCDSearchLen) {
		t.Fatalf("expected pooled fallback scans under -race to allocate < %d bytes, got %d", runs*maxZipEOCDSearchLen, delta)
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

func TestZipArchiveCacheForgedEOCDUsesActualBytesAndEvicts(t *testing.T) {
	ws := t.TempDir()
	// Create 3 archives each with ~60 KiB real CD, then forge EOCD cdSize=46 on each.
	paths := make([]string, 3)
	for i := range paths {
		paths[i] = filepath.Join(ws, fmt.Sprintf("forged_cd_%d.zip", i))
		makeCommentedZip(t, paths[i], 3, 20*1024)
		raw, err := os.ReadFile(paths[i])
		if err != nil {
			t.Fatal(err)
		}
		eocdOff := len(raw) - 22
		binary.LittleEndian.PutUint32(raw[eocdOff+12:eocdOff+16], 46)
		if err := os.WriteFile(paths[i], raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cache := newZipArchiveCache(maxCachedZipArchives)
	defer cache.closeAll()
	// Budget 200 KiB: fits 2 archives (~83 KiB actual init bytes each, including baseOffset probe),
	// must evict LRU on the 3rd even though EOCD claims 46B.
	cache.maxCDBytes = 200 * 1024

	a0, err := cache.get(paths[0], true, nil)
	if err != nil {
		t.Fatal(err)
	}
	f0 := a0.file
	if a0.cdSize < 60*1024 {
		t.Fatalf("expected cached archive to record actual init bytes >= 60 KiB (not forged 46), got %d", a0.cdSize)
	}
	if !a0.cdVerifiable {
		t.Fatalf("expected forged-cdSize archive within verify bounds to remain cdVerifiable=true")
	}

	a1, err := cache.get(paths[1], true, nil)
	if err != nil {
		t.Fatal(err)
	}
	f1 := a1.file
	if len(cache.entries) != 2 || cache.totalCDBytes != a0.cdSize+a1.cdSize {
		t.Fatalf("expected 2 entries and totalCDBytes=%d, got len=%d total=%d", a0.cdSize+a1.cdSize, len(cache.entries), cache.totalCDBytes)
	}

	a2, err := cache.get(paths[2], true, nil)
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
	if a2.cdSize < 60*1024 {
		t.Fatalf("expected a2 actual bytes >= 60 KiB, got %d", a2.cdSize)
	}
}

func TestBoundedZipInitReaderClearsTailBufOnDisable(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "tail_release.zip")
	makeCommentedZip(t, zipPath, 5, 1024)

	f, err := os.Open(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	cdOffset, _, _, _, ok, err := findZipEOCD(f, info.Size(), nil)
	if err != nil || !ok {
		t.Fatalf("findZipEOCD failed: ok=%v err=%v", ok, err)
	}
	tailBuf := make([]byte, info.Size()-cdOffset)
	if _, err := f.ReadAt(tailBuf, cdOffset); err != nil {
		t.Fatal(err)
	}

	br := newBoundedZipInitReader(f, maxZipCentralDirBytes+maxZipInitOverheadBytes, maxReadBytesPerExec, cdOffset, tailBuf)
	zr, err := zip.NewReader(br, info.Size())
	if err != nil {
		t.Fatalf("zip.NewReader failed: %v", err)
	}
	br.disable()
	if br.tailBuf != nil {
		t.Fatalf("expected boundedZipInitReader.disable() to clear tailBuf reference")
	}
	if br.diskBytesRead != 0 {
		t.Fatalf("expected 0 disk bytes read during in-memory tail init, got %d", br.diskBytesRead)
	}
	// Entry payload reads must continue working directly via *os.File after disable().
	if len(zr.File) != 5 {
		t.Fatalf("expected 5 entries, got %d", len(zr.File))
	}
	rc, err := zr.File[0].Open()
	if err != nil {
		t.Fatalf("entry open after disable failed: %v", err)
	}
	_ = rc.Close()
}

func TestZipCacheCRC32GatingOnShellAndBackgroundJobs(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "mutate_inplace.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "note.txt", data: []byte("aaaa")},
	})
	rawOrig, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatal(err)
	}

	// Build a second valid ZIP with identical file size by replacing the payload ("aaaa" -> "bbbb")
	// and updating the entry CRC32 in both the local header and central directory.
	var bufB bytes.Buffer
	zw := zip.NewWriter(&bufB)
	w, err := zw.CreateHeader(&zip.FileHeader{Name: "note.txt", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("bbbb")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	rawAlt := bufB.Bytes()

	// Ensure same-size archive image by rewriting rawOrig with Store method too.
	var bufA bytes.Buffer
	zwA := zip.NewWriter(&bufA)
	wA, err := zwA.CreateHeader(&zip.FileHeader{Name: "note.txt", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wA.Write([]byte("aaaa")); err != nil {
		t.Fatal(err)
	}
	if err := zwA.Close(); err != nil {
		t.Fatal(err)
	}
	rawOrig = bufA.Bytes()
	if len(rawOrig) != len(rawAlt) {
		t.Fatalf("expected identical archive sizes, got %d vs %d", len(rawOrig), len(rawAlt))
	}
	mustWriteBytes(t, zipPath, rawOrig)

	overwriteInPlaceSameSizeAndMtime := func(t *testing.T, data []byte) {
		t.Helper()
		origInfo, err := os.Stat(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(zipPath, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt(data, 0); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(zipPath, origInfo.ModTime(), origInfo.ModTime()); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("shell_executed_triggers_crc32_eviction", func(t *testing.T) {
		mustWriteBytes(t, zipPath, rawOrig)
		sb := &sandbox{
			ctx:        context.Background(),
			root:       ws,
			realRoot:   ws,
			readOnly:   false,
			staged:     make(map[string][]byte),
			ledger:     newExecLedger(),
		}
		defer sb.closeZipCache()

		za1, err := sb.getZipArchive(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		// Clean warm hit charges 0 bytes and reuses cached entry.
		beforeClean := sb.ledger.remainingReadBytes()
		zaClean, err := sb.getZipArchive(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		if zaClean != za1 {
			t.Fatalf("expected clean warm hit to reuse cached archive")
		}
		if sb.ledger.remainingReadBytes() != beforeClean {
			t.Fatalf("expected clean warm hit to charge 0 ledger bytes")
		}

		// Simulate sh.run / sh.check in-place overwrite with same size & mtime.
		overwriteInPlaceSameSizeAndMtime(t, rawAlt)
		sb.shellExecuted = true

		za2, err := sb.getZipArchive(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		if za2 == za1 {
			t.Fatalf("expected shellExecuted=true to run crc32FileRange and evict stale cache entry")
		}
	})

	t.Run("running_background_job_triggers_crc32_eviction", func(t *testing.T) {
		mustWriteBytes(t, zipPath, rawOrig)
		sb := &sandbox{
			ctx:      context.Background(),
			root:     ws,
			realRoot: ws,
			readOnly: false,
			staged:   make(map[string][]byte),
			ledger:   newExecLedger(),
		}
		defer sb.closeZipCache()

		za1, err := sb.getZipArchive(zipPath)
		if err != nil {
			t.Fatal(err)
		}

		// Start a real detached background job in globalJobs while sb.shellExecuted remains false.
		detached, job, _, _, _, _, jerr := globalJobs.RunWithDetach(context.Background(), "test-zip-bg-job", ws, "sleep 10", "", 20)
		if jerr != nil || !detached || job == nil {
			t.Fatalf("failed to start background job: detached=%v job=%v err=%v", detached, job, jerr)
		}
		t.Cleanup(func() {
			_, _ = globalJobs.Kill("test-zip-bg-job", ws, job.id)
			globalJobs.Remove(job.id)
		})
		if !globalJobs.HasRunningJobs() {
			t.Fatalf("expected globalJobs.HasRunningJobs() to be true")
		}

		overwriteInPlaceSameSizeAndMtime(t, rawAlt)
		za2, err := sb.getZipArchive(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		if za2 == za1 {
			t.Fatalf("expected active background job to run crc32FileRange and evict stale cache entry")
		}
	})

	t.Run("revert_removing_new_archive_invalidates_zip_cache", func(t *testing.T) {
		newZipRel := "reverted_new.zip"
		newZipAbs := filepath.Join(ws, newZipRel)
		sb := &sandbox{
			ctx:             context.Background(),
			root:            ws,
			realRoot:        ws,
			readOnly:        false,
			originals:       map[string]origFileSnap{newZipAbs: {existed: false}},
			originalOrder:   []string{newZipRel},
			absByRel:        map[string]string{newZipRel: newZipAbs},
			committedOnDisk: map[string]bool{newZipAbs: true},
			staged:          make(map[string][]byte),
			ledger:          newExecLedger(),
		}
		defer sb.closeZipCache()

		mustWriteBytes(t, newZipAbs, rawOrig)
		if _, err := sb.getZipArchive(newZipAbs); err != nil {
			t.Fatalf("getZipArchive on newly created archive failed: %v", err)
		}
		if len(sb.zipCache.entries) != 1 || !sb.zipVerified[newZipAbs] {
			t.Fatalf("expected archive to be cached and verified before revert")
		}
		if _, err := sb.revertAll(); err != nil {
			t.Fatalf("revertAll failed: %v", err)
		}
		if len(sb.zipCache.entries) != 0 {
			t.Fatalf("expected revertAll file removal to evict zip cache entry, got %d", len(sb.zipCache.entries))
		}
		if sb.zipVerified[newZipAbs] {
			t.Fatalf("expected revertAll file removal to clear zipVerified entry")
		}
	})
}

func make10000EntryBenchmarkZip(b *testing.B, path string) int64 {
	b.Helper()
	f, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for i := 0; i < 10_000; i++ {
		w, err := zw.CreateHeader(&zip.FileHeader{
			Name:   fmt.Sprintf("pkg/mod_%03d/file_%05d.go", i/100, i),
			Method: zip.Store,
		})
		if err != nil {
			_ = zw.Close()
			_ = f.Close()
			b.Fatal(err)
		}
		if _, err := fmt.Fprintf(w, "package mod\nconst ID = %d\n", i); err != nil {
			_ = zw.Close()
			_ = f.Close()
			b.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		b.Fatal(err)
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
	rf, err := os.Open(path)
	if err != nil {
		b.Fatal(err)
	}
	defer rf.Close()
	info, err := rf.Stat()
	if err != nil {
		b.Fatal(err)
	}
	_, cdSize, _, _, ok, err := findZipEOCD(rf, info.Size(), nil)
	if err != nil || !ok {
		b.Fatalf("findZipEOCD failed: ok=%v err=%v", ok, err)
	}
	return cdSize
}

func BenchmarkCat2_ZipCache_10000Entries(b *testing.B) {
	ws := b.TempDir()
	zipPath := filepath.Join(ws, "large_10k.zip")
	cdSize := make10000EntryBenchmarkZip(b, zipPath)

	b.Run("cold_open_quota_check", func(b *testing.B) {
		var totalLedgerBytes int64
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			cache := newZipArchiveCache(maxCachedZipArchives)
			ledger := newExecLedger()
			za, err := cache.get(zipPath, true, ledger)
			if err != nil {
				cache.closeAll()
				b.Fatal(err)
			}
			if !za.cdVerifiable {
				cache.closeAll()
				b.Fatalf("expected cdVerifiable=true")
			}
			totalLedgerBytes += maxReadBytesPerExec - ledger.remainingReadBytes()
			cache.closeAll()
		}
		b.StopTimer()
		avgBytes := float64(totalLedgerBytes) / float64(b.N)
		b.ReportMetric(avgBytes, "ledger-bytes/op")
		b.ReportMetric(avgBytes/float64(cdSize), "cd-ratio")
	})

	runWarm10Reads := func(b *testing.B, readOnly bool) {
		sessID := fmt.Sprintf("bench-zip-10k-%v-%d", readOnly, time.Now().UnixNano())
		defer globalSessionPool.closeAll()
		// Prime session cache.
		prime := runCodeExec(ExecRequest{
			Cwd:       ws,
			SessionId: sessID,
			ReadOnly:  readOnly,
			Code:      `zip.read("large_10k.zip", "pkg/mod_000/file_00000.go")`,
		})
		if prime.Error != "" {
			b.Fatalf("prime failed: %s", prime.Error)
		}
		code := `(() => {
			let total = 0;
			for (let i = 0; i < 10; i++) {
				total += zip.read("large_10k.zip", "pkg/mod_000/file_0000" + i + ".go").length;
			}
			return total;
		})()`
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd:       ws,
				SessionId: sessID,
				ReadOnly:  readOnly,
				Code:      code,
			})
			if res.Error != "" {
				b.Fatalf("warm read failed: %s", res.Error)
			}
		}
	}

	b.Run("code_read_10reads_warm_session", func(b *testing.B) {
		runWarm10Reads(b, true)
	})

	b.Run("code_exec_10reads_warm_session", func(b *testing.B) {
		runWarm10Reads(b, false)
	})
}

func TestZipMetaCacheBoundsAndEviction(t *testing.T) {
	mc := newZipMetaCache(3, 150)

	m1 := &zipArchiveMeta{abs: "/ws/a.zip", cdSize: 60, cdVerifiable: true}
	m2 := &zipArchiveMeta{abs: "/ws/b.zip", cdSize: 60, cdVerifiable: true}
	m3 := &zipArchiveMeta{abs: "/ws/c.zip", cdSize: 60, cdVerifiable: true}
	mUnver := &zipArchiveMeta{abs: "/ws/u.zip", cdSize: 10, cdVerifiable: false}

	// Non-verifiable metadata must not be cached.
	mc.put(mUnver)
	if mc.lookup(mUnver.abs) != nil {
		t.Fatalf("expected non-verifiable metadata not to be cached")
	}

	// Byte-budget eviction (maxCDBytes=150): m1 (60) + m2 (60) = 120 <= 150; adding m3 (60) evicts m1 (LRU).
	mc.put(m1)
	mc.put(m2)
	mc.touch(m1.abs, m1) // promote m1 to MRU so m2 becomes LRU
	mc.put(m3)

	if mc.lookup(m2.abs) != nil {
		t.Fatalf("expected LRU m2 to be evicted by byte budget")
	}
	if mc.lookup(m1.abs) != m1 || mc.lookup(m3.abs) != m3 {
		t.Fatalf("expected m1 and m3 to remain cached")
	}
	if mc.totalCDBytes != 120 {
		t.Fatalf("totalCDBytes=%d, want 120", mc.totalCDBytes)
	}

	// Count-bound eviction (maxEntries=3) with small entries.
	mcCount := newZipMetaCache(2, 1024)
	s1 := &zipArchiveMeta{abs: "/ws/sub/1.zip", cdSize: 10, cdVerifiable: true}
	s2 := &zipArchiveMeta{abs: "/ws/sub/2.zip", cdSize: 10, cdVerifiable: true}
	s3 := &zipArchiveMeta{abs: "/other/3.zip", cdSize: 10, cdVerifiable: true}
	mcCount.put(s1)
	mcCount.put(s2)
	mcCount.put(s3)
	if mcCount.lookup(s1.abs) != nil || mcCount.lookup(s2.abs) != s2 || mcCount.lookup(s3.abs) != s3 {
		t.Fatalf("expected count bound=2 to evict s1 and keep s2, s3")
	}

	// invalidateRoots only evicts paths under matching root.
	mcCount.invalidateRoots([]string{"/ws"})
	if mcCount.lookup(s2.abs) != nil {
		t.Fatalf("expected /ws/sub/2.zip to be evicted by invalidateRoots(/ws)")
	}
	if mcCount.lookup(s3.abs) != s3 {
		t.Fatalf("expected /other/3.zip to survive invalidateRoots(/ws)")
	}

	// invalidatePath evicts exact matching path.
	mcCount.invalidatePath("/other/3.zip")
	if mcCount.lookup(s3.abs) != nil || mcCount.totalCDBytes != 0 {
		t.Fatalf("expected /other/3.zip to be evicted by invalidatePath")
	}
}

func TestStatelessZipMetaCacheReuseAndFDFree(t *testing.T) {
	ws := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(realWS, "stateless.zip")
	t.Cleanup(func() { globalZipMetaCache.invalidatePath(zipPath) })

	var entries []zipTestEntry
	for i := 0; i < 64; i++ {
		entries = append(entries, zipTestEntry{
			name: fmt.Sprintf("pkg/file_%02d.txt", i),
			data: fmt.Appendf(nil, "line1-%02d\nNEEDLE_%02d\nline3-%02d\n", i, i, i),
		})
	}
	writeTestZip(t, zipPath, entries)

	// Turn 1 (stateless zip.read): populates globalZipMetaCache and closes its turn-local FD on exit.
	res1 := runCodeExec(ExecRequest{
		Cwd:      ws,
		ReadOnly: true,
		Code:     `zip.read("stateless.zip", "pkg/file_42.txt")`,
	})
	if res1.Error != "" || res1.Result != "line1-42\nNEEDLE_42\nline3-42\n" {
		t.Fatalf("turn 1 failed: result=%v err=%q", res1.Result, res1.Error)
	}

	meta1 := globalZipMetaCache.lookup(zipPath)
	if meta1 == nil {
		t.Fatalf("expected globalZipMetaCache to contain %q after turn 1", zipPath)
	}
	if meta1.initReader != nil && meta1.initReader.r.Load() != nil {
		t.Fatalf("expected cached zipArchiveMeta to detach initReader FD after stateless turn exit")
	}

	// Turn 2 (stateless zip.list) and Turn 3 (stateless zip.grep) and Turn 4 (stateless zip.read line range)
	// must all reuse the exact same *zipArchiveMeta without re-parsing the central directory.
	for _, tc := range []struct {
		name string
		code string
	}{
		{"list", `zip.list("stateless.zip", { maxEntries: 10 }).totalEntries`},
		{"grep", `zip.grep("stateless.zip", "NEEDLE_42").length`},
		{"read_lines", `zip.read("stateless.zip", "pkg/file_42.txt", 2, 2)`},
	} {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code:     tc.code,
		})
		if res.Error != "" {
			t.Fatalf("%s failed: %s", tc.name, res.Error)
		}
		metaNow := globalZipMetaCache.lookup(zipPath)
		if metaNow != meta1 {
			t.Fatalf("%s: expected unchanged archive to reuse cached *zipArchiveMeta (%p vs %p)", tc.name, metaNow, meta1)
		}
	}

	// Cached dataOffset for file_42 must be populated and reused across stateless turns.
	idx42, _ := meta1.findEntryWithIndex("pkg/file_42.txt")
	if idx42 < 0 || idx42 >= len(meta1.dataOffsets) || meta1.dataOffsets[idx42].Load() < 0 {
		t.Fatalf("expected cached dataOffset to be populated for pkg/file_42.txt")
	}

	// Because globalZipMetaCache holds zero open FDs, renaming and removing the file must succeed immediately.
	renamed := filepath.Join(realWS, "renamed.zip")
	if err := os.Rename(zipPath, renamed); err != nil {
		t.Fatalf("expected rename of cached archive to succeed without FD lock: %v", err)
	}
	if err := os.Remove(renamed); err != nil {
		t.Fatalf("expected remove of renamed archive to succeed: %v", err)
	}
}

func TestStatelessZipMetaCacheInPlaceOverwriteAndTrailingBytes(t *testing.T) {
	ws := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(realWS, "inplace.zip")
	t.Cleanup(func() { globalZipMetaCache.invalidatePath(zipPath) })

	makeStoreZip := func(payload string, trailing string) []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.CreateHeader(&zip.FileHeader{Name: "data.txt", Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(payload)); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return append(buf.Bytes(), []byte(trailing)...)
	}

	rawV1 := makeStoreZip("aaaa", "TAIL0001")
	rawV2 := makeStoreZip("bbbb", "TAIL0001")
	rawTrailMut := makeStoreZip("bbbb", "TAIL0002")
	if len(rawV1) != len(rawV2) || len(rawV2) != len(rawTrailMut) {
		t.Fatalf("expected equal archive lengths: %d %d %d", len(rawV1), len(rawV2), len(rawTrailMut))
	}
	mustWriteBytes(t, zipPath, rawV1)

	overwriteSameSizeAndMtime := func(data []byte) {
		t.Helper()
		origInfo, err := os.Stat(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(zipPath, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt(data, 0); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(zipPath, origInfo.ModTime(), origInfo.ModTime()); err != nil {
			t.Fatal(err)
		}
	}

	// Turn 1 caches v1.
	res1 := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: `zip.read("inplace.zip", "data.txt")`})
	if res1.Error != "" || res1.Result != "aaaa" {
		t.Fatalf("turn 1: got result=%v err=%q, want aaaa", res1.Result, res1.Error)
	}
	meta1 := globalZipMetaCache.lookup(zipPath)
	if meta1 == nil {
		t.Fatalf("expected meta1 to be cached")
	}

	// Same-size, same-mtime in-place overwrite must invalidate via crc32FileRange.
	overwriteSameSizeAndMtime(rawV2)
	res2 := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: `zip.read("inplace.zip", "data.txt")`})
	if res2.Error != "" || res2.Result != "bbbb" {
		t.Fatalf("turn 2: got result=%v err=%q, want bbbb", res2.Result, res2.Error)
	}
	meta2 := globalZipMetaCache.lookup(zipPath)
	if meta2 == nil || meta2 == meta1 {
		t.Fatalf("expected same-size/same-mtime overwrite to replace cached *zipArchiveMeta")
	}

	// Trailing-byte mutation (same size, same mtime) must also invalidate via crc32FileRange over [cdOffset..EOF].
	overwriteSameSizeAndMtime(rawTrailMut)
	res3 := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: `zip.read("inplace.zip", "data.txt")`})
	if res3.Error != "" || res3.Result != "bbbb" {
		t.Fatalf("turn 3: got result=%v err=%q, want bbbb", res3.Result, res3.Error)
	}
	meta3 := globalZipMetaCache.lookup(zipPath)
	if meta3 == nil || meta3 == meta2 {
		t.Fatalf("expected trailing-byte mutation to replace cached *zipArchiveMeta")
	}
}

func TestStatelessZipMetaCacheSandboxEditInvalidation(t *testing.T) {
	ws := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(realWS, "edit_inv.zip")
	t.Cleanup(func() { globalZipMetaCache.invalidatePath(zipPath) })

	v1 := makeZipBytes(t, []zipTestEntry{{name: "ver.txt", data: []byte("v1\n")}})
	v2 := makeZipBytes(t, []zipTestEntry{{name: "ver.txt", data: []byte("v2\n")}})
	mustWriteBytes(t, zipPath, v1)

	sb := &sandbox{
		root:            ws,
		realRoot:        realWS,
		atomic:          true,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		committedData:   make(map[string][]byte),
		staged:          make(map[string][]byte),
		netDiffCache:    make(map[string]cachedNetDiff),
		ctx:             context.Background(),
		ledger:          newExecLedger(),
	}
	defer sb.closeZipCache()

	if _, err := sb.getZipArchive(zipPath); err != nil {
		t.Fatalf("initial getZipArchive: %v", err)
	}
	if globalZipMetaCache.lookup(zipPath) == nil {
		t.Fatalf("expected globalZipMetaCache entry after getZipArchive")
	}

	// commitStaged -> afterWriteResolvedFileWithHint -> invalidateZipCachePath must evict global cache.
	if err := sb.stageWrite(zipPath, "edit_inv.zip", v2); err != nil {
		t.Fatalf("stageWrite: %v", err)
	}
	if err := sb.commitStaged(); err != nil {
		t.Fatalf("commitStaged: %v", err)
	}
	if globalZipMetaCache.lookup(zipPath) != nil {
		t.Fatalf("expected commitStaged to evict globalZipMetaCache entry")
	}

	// Re-prime, then test invalidateCommittedData evicts global cache under workspace root.
	if _, err := sb.getZipArchive(zipPath); err != nil {
		t.Fatalf("re-prime getZipArchive: %v", err)
	}
	if globalZipMetaCache.lookup(zipPath) == nil {
		t.Fatalf("expected globalZipMetaCache entry after re-prime")
	}
	sb.invalidateCommittedData()
	if globalZipMetaCache.lookup(zipPath) != nil {
		t.Fatalf("expected invalidateCommittedData to evict globalZipMetaCache entry")
	}

	// Re-prime, then test disableCommittedData evicts global cache under workspace root.
	if _, err := sb.getZipArchive(zipPath); err != nil {
		t.Fatalf("re-prime 2 getZipArchive: %v", err)
	}
	sb.disableCommittedData()
	if globalZipMetaCache.lookup(zipPath) != nil {
		t.Fatalf("expected disableCommittedData to evict globalZipMetaCache entry")
	}

	// Re-prime, then test revertAll evicts global cache.
	if _, err := sb.getZipArchive(zipPath); err != nil {
		t.Fatalf("re-prime 3 getZipArchive: %v", err)
	}
	if _, err := sb.revertAll(); err != nil {
		t.Fatalf("revertAll: %v", err)
	}
	if globalZipMetaCache.lookup(zipPath) != nil {
		t.Fatalf("expected revertAll to evict globalZipMetaCache entry")
	}
}

func TestStatelessZipMetaCacheConcurrentReads(t *testing.T) {
	ws := t.TempDir()
	realWS, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatal(err)
	}
	zipPath := filepath.Join(realWS, "concurrent_stateless.zip")
	t.Cleanup(func() { globalZipMetaCache.invalidatePath(zipPath) })

	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for i := 0; i < 40; i++ {
		method := zip.Deflate
		if i%2 == 0 {
			method = zip.Store
		}
		w, err := zw.CreateHeader(&zip.FileHeader{
			Name:   fmt.Sprintf("dir/e_%02d.txt", i),
			Method: method,
		})
		if err != nil {
			_ = zw.Close()
			_ = f.Close()
			t.Fatal(err)
		}
		if _, err := fmt.Fprintf(w, "header-%02d\nMATCH_%02d\nfooter-%02d\n", i, i, i); err != nil {
			_ = zw.Close()
			_ = f.Close()
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	const workers = 8
	const iters = 12
	errCh := make(chan error, workers*iters)
	var wg sync.WaitGroup
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				entryIdx := (worker*iters + i) % 40
				var code string
				var want string
				switch i % 3 {
				case 0:
					code = fmt.Sprintf(`zip.read("concurrent_stateless.zip", "dir/e_%02d.txt")`, entryIdx)
					want = fmt.Sprintf("header-%02d\nMATCH_%02d\nfooter-%02d\n", entryIdx, entryIdx, entryIdx)
				case 1:
					code = fmt.Sprintf(`zip.read("concurrent_stateless.zip", "dir/e_%02d.txt", 2, 2)`, entryIdx)
					want = fmt.Sprintf("MATCH_%02d", entryIdx)
				case 2:
					code = fmt.Sprintf(`zip.grep("concurrent_stateless.zip", "MATCH_%02d")[0].text`, entryIdx)
					want = fmt.Sprintf("MATCH_%02d", entryIdx)
				}
				res := runCodeExec(ExecRequest{
					Cwd:      ws,
					ReadOnly: true,
					Code:     code,
				})
				if res.Error != "" {
					errCh <- fmt.Errorf("worker %d iter %d (%s): %s", worker, i, code, res.Error)
					return
				}
				if got, _ := res.Result.(string); got != want {
					errCh <- fmt.Errorf("worker %d iter %d (%s): got %q, want %q", worker, i, code, got, want)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestOpenZipEntryFallback_IsolatedFromCreatorInitReaderAndEnforcesQuota(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "shared.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "hello.txt", data: []byte("hello shared meta world")},
	})

	mc := newZipMetaCache(4, maxCachedZipDirBytes)
	cacheA := newZipArchiveCache(4)
	cacheA.metaCache = mc
	defer cacheA.closeAll()
	if _, err := cacheA.get(zipPath, true, nil); err != nil {
		t.Fatalf("cacheA.get: %v", err)
	}

	cacheB := newZipArchiveCache(4)
	cacheB.metaCache = mc
	defer cacheB.closeAll()
	zaB, err := cacheB.get(zipPath, true, nil)
	if err != nil {
		t.Fatalf("cacheB.get: %v", err)
	}
	if zaB.ownsInitReader {
		t.Fatalf("expected cacheB hit to have ownsInitReader=false")
	}

	// Open fallback from zaB while zaA is still open, then immediately close zaA.
	// Because zaB must open from zaB.file (not zaA's initReader), reading rc must succeed.
	idx, zf := zaB.findEntryWithIndex("hello.txt")
	if zf == nil {
		t.Fatalf("missing hello.txt")
	}
	ledger := newExecLedger()
	rc, err := openZipEntryFallback(zaB, idx, zf, ledger)
	if err != nil {
		t.Fatalf("openZipEntryFallback: %v", err)
	}
	defer rc.Close()
	cacheA.closeAll() // detach & close creator FD while cacheB reader is still alive
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll after creator close failed (leaked creator FD?): %v", err)
	}
	if string(got) != "hello shared meta world" {
		t.Fatalf("got %q, want %q", string(got), "hello shared meta world")
	}
	if ledger.fileReadBytes == 0 {
		t.Fatalf("expected openZipEntryFallback to charge ledger fileReadBytes")
	}

	// Exhausted ledger quota must fail closed on fallback reopen.
	tinyLedger := newExecLedger()
	tinyLedger.fileReadBytes = tinyLedger.remainingReadBytes() - 1
	if _, err := openZipEntryFallback(zaB, idx, zf, tinyLedger); err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
		t.Fatalf("expected quota error on fallback reopen, got: %v", err)
	}
}

func buildSyntheticTLV(tag uint16, payload []byte) []byte {
	buf := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint16(buf[0:2], tag)
	binary.LittleEndian.PutUint16(buf[2:4], uint16(len(payload)))
	copy(buf[4:], payload)
	return buf
}

func buildSyntheticCDHeader(name string, compSize32, uncompSize32, headerOff32 uint32, extra, comment []byte) []byte {
	const (
		cdHeaderSig = 0x02014b50
		cdHeaderLen = 46
	)
	buf := make([]byte, cdHeaderLen+len(name)+len(extra)+len(comment))
	binary.LittleEndian.PutUint32(buf[0:4], cdHeaderSig)
	binary.LittleEndian.PutUint32(buf[20:24], compSize32)
	binary.LittleEndian.PutUint32(buf[24:28], uncompSize32)
	binary.LittleEndian.PutUint16(buf[28:30], uint16(len(name)))
	binary.LittleEndian.PutUint16(buf[30:32], uint16(len(extra)))
	binary.LittleEndian.PutUint16(buf[32:34], uint16(len(comment)))
	binary.LittleEndian.PutUint32(buf[42:46], headerOff32)
	off := cdHeaderLen
	copy(buf[off:], name)
	off += len(name)
	copy(buf[off:], extra)
	off += len(extra)
	copy(buf[off:], comment)
	return buf
}

func stubZipFiles(names ...string) []*zip.File {
	files := make([]*zip.File, len(names))
	for i, name := range names {
		files[i] = &zip.File{FileHeader: zip.FileHeader{Name: name}}
	}
	return files
}

func appendUint64LE(dst []byte, vals ...uint64) []byte {
	for _, v := range vals {
		dst = binary.LittleEndian.AppendUint64(dst, v)
	}
	return dst
}

func TestParseZipHeaderOffsetsAt_Zip64AndGuards(t *testing.T) {
	const (
		uint32Max  = 0xffffffff
		zip64Tag   = 0x0001
		otherTagA  = 0x5455
		otherTagB  = 0x7875
		bigOffset1 = uint64(5_000_000_000)
	)

	nonZip64Prefix := append(
		buildSyntheticTLV(otherTagA, []byte{1, 2, 3, 4, 5}),
		buildSyntheticTLV(otherTagB, []byte{9, 8})...,
	)

	t.Run("valid_zip64_sentinel_combinations_and_tlv_skip", func(t *testing.T) {
		cases := []struct {
			name         string
			uncompSize32 uint32
			compSize32   uint32
			z64Payload   []byte
			baseOffset   int64
			wantOffset   int64
		}{
			{
				name:         "neither_size_sentinel",
				uncompSize32: 128,
				compSize32:   64,
				z64Payload:   appendUint64LE(nil, bigOffset1),
				baseOffset:   0,
				wantOffset:   int64(bigOffset1),
			},
			{
				name:         "uncomp_size_sentinel_only",
				uncompSize32: uint32Max,
				compSize32:   64,
				z64Payload:   appendUint64LE(nil, 1<<34, bigOffset1+1),
				baseOffset:   0,
				wantOffset:   int64(bigOffset1 + 1),
			},
			{
				name:         "comp_size_sentinel_only",
				uncompSize32: 128,
				compSize32:   uint32Max,
				z64Payload:   appendUint64LE(nil, 1<<33, bigOffset1+2),
				baseOffset:   0,
				wantOffset:   int64(bigOffset1 + 2),
			},
			{
				name:         "both_size_sentinels",
				uncompSize32: uint32Max,
				compSize32:   uint32Max,
				z64Payload:   appendUint64LE(nil, 1<<35, 1<<34, bigOffset1+3),
				baseOffset:   0,
				wantOffset:   int64(bigOffset1 + 3),
			},
			{
				name:         "both_size_sentinels_with_nonzero_baseOffset",
				uncompSize32: uint32Max,
				compSize32:   uint32Max,
				z64Payload:   appendUint64LE(nil, 1<<35, 1<<34, bigOffset1+4),
				baseOffset:   32,
				wantOffset:   int64(bigOffset1+4) + 32,
			},
			{
				name:         "max_int64_offset_with_zero_baseOffset",
				uncompSize32: 10,
				compSize32:   10,
				z64Payload:   appendUint64LE(nil, uint64(math.MaxInt64)),
				baseOffset:   0,
				wantOffset:   math.MaxInt64,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				extra := append(append([]byte(nil), nonZip64Prefix...), buildSyntheticTLV(zip64Tag, tc.z64Payload)...)
				cd := buildSyntheticCDHeader("big.bin", tc.compSize32, tc.uncompSize32, uint32Max, extra, []byte("cmt"))
				tailBuf := make([]byte, int(tc.baseOffset)+len(cd))
				copy(tailBuf[tc.baseOffset:], cd)

				got := parseZipHeaderOffsetsAt(tailBuf, tc.baseOffset, stubZipFiles("big.bin"))
				if len(got) != 1 || got[0] != tc.wantOffset {
					t.Fatalf("parseZipHeaderOffsetsAt got %v, want [%d]", got, tc.wantOffset)
				}
			})
		}
	})

	t.Run("multi_entry_mixed_32bit_and_zip64", func(t *testing.T) {
		e1 := buildSyntheticCDHeader("small.txt", 10, 20, 1234, buildSyntheticTLV(otherTagA, []byte{1, 2}), []byte("c1"))
		e2Extra := append(append([]byte(nil), nonZip64Prefix...), buildSyntheticTLV(zip64Tag, appendUint64LE(nil, 1<<33, bigOffset1))...)
		e2 := buildSyntheticCDHeader("huge.bin", 50, uint32Max, uint32Max, e2Extra, nil)
		const baseOff = int64(16)
		tailBuf := make([]byte, int(baseOff)+len(e1)+len(e2))
		copy(tailBuf[baseOff:], e1)
		copy(tailBuf[int(baseOff)+len(e1):], e2)

		got := parseZipHeaderOffsetsAt(tailBuf, baseOff, stubZipFiles("small.txt", "huge.bin"))
		if len(got) != 2 || got[0] != 1234+baseOff || got[1] != int64(bigOffset1)+baseOff {
			t.Fatalf("got %v, want [%d %d]", got, 1234+baseOff, int64(bigOffset1)+baseOff)
		}
	})

	t.Run("invalid_and_overflow_cases_return_nil", func(t *testing.T) {
		validZ64CD := buildSyntheticCDHeader(
			"entry.bin", 10, 20, uint32Max,
			buildSyntheticTLV(zip64Tag, appendUint64LE(nil, bigOffset1)),
			nil,
		)

		badSigCD := append([]byte(nil), validZ64CD...)
		binary.LittleEndian.PutUint32(badSigCD[0:4], 0xdeadbeef)

		truncBodyCD := append([]byte(nil), validZ64CD[:len(validZ64CD)-1]...)

		// TLV header declares payload size 16, but only 6 bytes follow.
		truncTLVExtra := make([]byte, 4+6)
		binary.LittleEndian.PutUint16(truncTLVExtra[0:2], zip64Tag)
		binary.LittleEndian.PutUint16(truncTLVExtra[2:4], 16)

		cases := []struct {
			name       string
			tailBuf    []byte
			baseOffset int64
			files      []*zip.File
		}{
			{
				name:       "negative_baseOffset",
				tailBuf:    validZ64CD,
				baseOffset: -1,
				files:      stubZipFiles("entry.bin"),
			},
			{
				name:       "baseOffset_past_tailBuf",
				tailBuf:    validZ64CD,
				baseOffset: int64(len(validZ64CD)) + 1,
				files:      stubZipFiles("entry.bin"),
			},
			{
				name:       "truncated_cd_header",
				tailBuf:    validZ64CD[:45],
				baseOffset: 0,
				files:      stubZipFiles("entry.bin"),
			},
			{
				name:       "bad_cd_signature",
				tailBuf:    badSigCD,
				baseOffset: 0,
				files:      stubZipFiles("entry.bin"),
			},
			{
				name:       "truncated_entry_body",
				tailBuf:    truncBodyCD,
				baseOffset: 0,
				files:      stubZipFiles("entry.bin"),
			},
			{
				name:       "entry_name_mismatch",
				tailBuf:    validZ64CD,
				baseOffset: 0,
				files:      stubZipFiles("different.bin"),
			},
			{
				name:       "truncated_tlv_payload",
				tailBuf:    buildSyntheticCDHeader("entry.bin", 10, 20, uint32Max, truncTLVExtra, nil),
				baseOffset: 0,
				files:      stubZipFiles("entry.bin"),
			},
			{
				name:       "short_zip64_field_during_uncomp_skip",
				tailBuf:    buildSyntheticCDHeader("entry.bin", 10, uint32Max, uint32Max, buildSyntheticTLV(zip64Tag, make([]byte, 4)), nil),
				baseOffset: 0,
				files:      stubZipFiles("entry.bin"),
			},
			{
				name:       "short_zip64_field_during_comp_skip",
				tailBuf:    buildSyntheticCDHeader("entry.bin", uint32Max, 10, uint32Max, buildSyntheticTLV(zip64Tag, make([]byte, 4)), nil),
				baseOffset: 0,
				files:      stubZipFiles("entry.bin"),
			},
			{
				name:       "short_zip64_field_during_comp_skip_after_uncomp",
				tailBuf:    buildSyntheticCDHeader("entry.bin", uint32Max, uint32Max, uint32Max, buildSyntheticTLV(zip64Tag, make([]byte, 12)), nil),
				baseOffset: 0,
				files:      stubZipFiles("entry.bin"),
			},
			{
				name:       "short_zip64_field_missing_offset_bytes_after_skips",
				tailBuf:    buildSyntheticCDHeader("entry.bin", uint32Max, uint32Max, uint32Max, buildSyntheticTLV(zip64Tag, make([]byte, 20)), nil),
				baseOffset: 0,
				files:      stubZipFiles("entry.bin"),
			},
			{
				name:       "missing_zip64_tag_empty_extra",
				tailBuf:    buildSyntheticCDHeader("entry.bin", 10, 20, uint32Max, nil, nil),
				baseOffset: 0,
				files:      stubZipFiles("entry.bin"),
			},
			{
				name:       "missing_zip64_tag_only_other_tlvs",
				tailBuf:    buildSyntheticCDHeader("entry.bin", 10, 20, uint32Max, nonZip64Prefix, nil),
				baseOffset: 0,
				files:      stubZipFiles("entry.bin"),
			},
			{
				name:       "missing_zip64_tag_trailing_short_extra",
				tailBuf:    buildSyntheticCDHeader("entry.bin", 10, 20, uint32Max, []byte{0x01, 0x00, 0x08}, nil),
				baseOffset: 0,
				files:      stubZipFiles("entry.bin"),
			},
			{
				name:       "rawOff_exceeds_max_int64",
				tailBuf:    buildSyntheticCDHeader("entry.bin", 10, 20, uint32Max, buildSyntheticTLV(zip64Tag, appendUint64LE(nil, uint64(math.MaxInt64)+1)), nil),
				baseOffset: 0,
				files:      stubZipFiles("entry.bin"),
			},
			{
				name: "headerOff_plus_baseOffset_overflows_int64",
				tailBuf: append(
					make([]byte, 16),
					buildSyntheticCDHeader("entry.bin", 10, 20, uint32Max, buildSyntheticTLV(zip64Tag, appendUint64LE(nil, uint64(math.MaxInt64))), nil)...,
				),
				baseOffset: 16,
				files:      stubZipFiles("entry.bin"),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := parseZipHeaderOffsetsAt(tc.tailBuf, tc.baseOffset, tc.files); got != nil {
					t.Fatalf("expected nil for %s, got %v", tc.name, got)
				}
			})
		}
	})
}

func TestParseZipHeaderOffsets_FallbackAndEntryDataOffset(t *testing.T) {
	const (
		uint32Max  = 0xffffffff
		zip64Tag   = 0x0001
		bigOffset1 = uint64(5_000_000_000)
	)
	cd := buildSyntheticCDHeader(
		"payload.bin", 10, 20, uint32Max,
		buildSyntheticTLV(zip64Tag, appendUint64LE(nil, bigOffset1)),
		nil,
	)
	files := stubZipFiles("payload.bin")

	t.Run("empty_files_returns_nil", func(t *testing.T) {
		if got := parseZipHeaderOffsets(cd, 0, int64(len(cd)), int64(len(cd)), nil); got != nil {
			t.Fatalf("expected nil for empty files, got %v", got)
		}
	})

	t.Run("negative_baseOffset_returns_nil", func(t *testing.T) {
		if got := parseZipHeaderOffsets(cd, 100, int64(len(cd)), 50, files); got != nil {
			t.Fatalf("expected nil for negative baseOffset, got %v", got)
		}
	})

	t.Run("sfx_nonzero_baseOffset_succeeds_without_fallback", func(t *testing.T) {
		const sfxPrefix = int64(24)
		tailBuf := make([]byte, int(sfxPrefix)+len(cd))
		copy(tailBuf[sfxPrefix:], cd)
		cdOffset := int64(100)
		cdSize := int64(len(cd))
		eocdOffset := cdOffset + cdSize + sfxPrefix

		got := parseZipHeaderOffsets(tailBuf, cdOffset, cdSize, eocdOffset, files)
		want := int64(bigOffset1) + sfxPrefix
		if len(got) != 1 || got[0] != want {
			t.Fatalf("got %v, want [%d]", got, want)
		}
	})

	t.Run("zip64_layout_baseOffset_fails_and_falls_back_to_zero", func(t *testing.T) {
		// Simulate Zip64 EOCD + Locator (76 bytes) sitting between CD and standard EOCD:
		// eocdOffset - cdSize - cdOffset == 76 (> 0), while CD bytes sit at index 0 of tailBuf.
		const z64BetweenLen = int64(76)
		tailBuf := make([]byte, len(cd)+int(z64BetweenLen))
		copy(tailBuf[0:], cd)
		cdOffset := int64(100)
		cdSize := int64(len(cd))
		eocdOffset := cdOffset + cdSize + z64BetweenLen

		got := parseZipHeaderOffsets(tailBuf, cdOffset, cdSize, eocdOffset, files)
		if len(got) != 1 || got[0] != int64(bigOffset1) {
			t.Fatalf("expected fallback to offset 0 returning [%d], got %v", bigOffset1, got)
		}
	})

	t.Run("nil_headerOffsets_falls_back_to_f_DataOffset", func(t *testing.T) {
		// Confirm that when parseZipHeaderOffsetsAt returns nil (e.g. truncated Zip64 extra field),
		// cachedZipArchive.entryDataOffset falls back cleanly to f.DataOffset().
		shortZ64CD := buildSyntheticCDHeader("hello.txt", uint32Max, uint32Max, uint32Max, buildSyntheticTLV(zip64Tag, make([]byte, 20)), nil)
		headerOffsets := parseZipHeaderOffsetsAt(shortZ64CD, 0, stubZipFiles("hello.txt"))
		if headerOffsets != nil {
			t.Fatalf("expected nil headerOffsets for truncated Zip64 extra field, got %v", headerOffsets)
		}

		ws := t.TempDir()
		zipPath := filepath.Join(ws, "fallback.zip")
		writeTestZip(t, zipPath, []zipTestEntry{{name: "hello.txt", data: []byte("hello fallback")}})

		cache := newZipArchiveCache(4)
		defer cache.closeAll()
		za, err := cache.get(zipPath, false, nil)
		if err != nil {
			t.Fatalf("cache.get: %v", err)
		}
		za.headerOffsets = headerOffsets // nil
		za.dataOffsets = nil

		idx, zf := za.findEntryWithIndex("hello.txt")
		if zf == nil {
			t.Fatalf("missing hello.txt")
		}
		wantOff, err := zf.DataOffset()
		if err != nil {
			t.Fatalf("zf.DataOffset: %v", err)
		}
		gotOff, err := za.entryDataOffset(idx, zf)
		if err != nil {
			t.Fatalf("entryDataOffset fallback failed: %v", err)
		}
		if gotOff != wantOff {
			t.Fatalf("entryDataOffset got %d, want %d", gotOff, wantOff)
		}
	})
}
