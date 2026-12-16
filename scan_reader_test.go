package main

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

type recordingReader struct {
	r         io.Reader
	readSizes []int
}

func (rr *recordingReader) Read(p []byte) (int, error) {
	rr.readSizes = append(rr.readSizes, len(p))
	return rr.r.Read(p)
}

type dataAndErrReader struct {
	data []byte
	err  error
	done bool
}

func (r *dataAndErrReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	r.done = true
	n := copy(p, r.data)
	return n, r.err
}

func TestReadStreamForScanInto(t *testing.T) {
	t.Run("early_nul_detection", func(t *testing.T) {
		payload := make([]byte, 256*1024)
		for i := range payload {
			payload[i] = 'a'
		}
		payload[100] = 0x00

		rr := &recordingReader{r: bytes.NewReader(payload)}
		buf, bytesRead, isBinary, exceeded, err := readStreamForScanInto(rr, nil, 1024*1024, int64(len(payload)), true)
		if err != nil || !isBinary || exceeded {
			t.Fatalf("got isBinary=%v exceeded=%v err=%v, want isBinary=true exceeded=false err=nil", isBinary, exceeded, err)
		}
		if bytesRead <= 0 || bytesRead > scanStreamSniffBytes {
			t.Fatalf("expected 0 < bytesRead <= %d, got %d", scanStreamSniffBytes, bytesRead)
		}
		if int64(len(buf)) != bytesRead {
			t.Fatalf("len(buf)=%d != bytesRead=%d", len(buf), bytesRead)
		}
		if cap(buf) != scanStreamSniffBytes {
			t.Fatalf("expected initial sniff cap=%d, got %d", scanStreamSniffBytes, cap(buf))
		}
	})

	t.Run("late_nul_detection_and_chunk_cap", func(t *testing.T) {
		payload := make([]byte, 256*1024)
		for i := range payload {
			payload[i] = 'b'
		}
		payload[scanStreamSniffBytes+4096] = 0x00

		rr := &recordingReader{r: bytes.NewReader(payload)}
		buf, bytesRead, isBinary, exceeded, err := readStreamForScanInto(rr, nil, 1024*1024, int64(len(payload)), true)
		if err != nil || !isBinary || exceeded {
			t.Fatalf("got isBinary=%v exceeded=%v err=%v, want isBinary=true exceeded=false err=nil", isBinary, exceeded, err)
		}
		maxExpected := int64(scanStreamSniffBytes + scanStreamChunkBytes)
		if bytesRead <= scanStreamSniffBytes || bytesRead > maxExpected {
			t.Fatalf("expected %d < bytesRead <= %d, got %d", scanStreamSniffBytes, maxExpected, bytesRead)
		}
		if int64(len(buf)) != bytesRead {
			t.Fatalf("len(buf)=%d != bytesRead=%d", len(buf), bytesRead)
		}
		if len(rr.readSizes) < 2 {
			t.Fatalf("expected at least 2 reads, got %v", rr.readSizes)
		}
		if rr.readSizes[0] != scanStreamSniffBytes {
			t.Fatalf("first read size=%d, want %d", rr.readSizes[0], scanStreamSniffBytes)
		}
		for i, sz := range rr.readSizes[1:] {
			if sz > scanStreamChunkBytes {
				t.Fatalf("post-sniff read[%d] size=%d exceeds chunk cap %d", i+1, sz, scanStreamChunkBytes)
			}
		}
	})

	t.Run("nul_at_max_bytes_overflow_sentinel", func(t *testing.T) {
		payload := append(bytes.Repeat([]byte("C"), 128), 0x00)
		buf, bytesRead, isBinary, exceeded, err := readStreamForScanInto(bytes.NewReader(payload), nil, 128, 129, true)
		if err != nil || isBinary || !exceeded {
			t.Fatalf("got isBinary=%v exceeded=%v err=%v, want isBinary=false exceeded=true err=nil", isBinary, exceeded, err)
		}
		if bytesRead != 129 || len(buf) != 129 {
			t.Fatalf("got bytesRead=%d len(buf)=%d, want 129", bytesRead, len(buf))
		}
	})

	t.Run("nul_with_cooccurring_read_error_prefers_binary", func(t *testing.T) {
		ioErr := errors.New("boom")
		r := &dataAndErrReader{
			data: []byte{'a', 'b', 0x00, 'c'},
			err:  ioErr,
		}
		buf, bytesRead, isBinary, exceeded, err := readStreamForScanInto(r, nil, 1024, 0, true)
		if err != nil || !isBinary || exceeded {
			t.Fatalf("got isBinary=%v exceeded=%v err=%v, want isBinary=true exceeded=false err=nil", isBinary, exceeded, err)
		}
		if bytesRead != 4 || len(buf) != 4 {
			t.Fatalf("got bytesRead=%d len(buf)=%d, want 4", bytesRead, len(buf))
		}
	})

	t.Run("non_eof_read_error_returns_partial_bytes", func(t *testing.T) {
		ioErr := errors.New("disk read failed")
		r := &dataAndErrReader{
			data: bytes.Repeat([]byte("Z"), 512),
			err:  ioErr,
		}
		buf, bytesRead, isBinary, exceeded, err := readStreamForScanInto(r, nil, 4096, 1024, true)
		if !errors.Is(err, ioErr) || isBinary || exceeded {
			t.Fatalf("got isBinary=%v exceeded=%v err=%v, want isBinary=false exceeded=false err=%v", isBinary, exceeded, err, ioErr)
		}
		if bytesRead != 512 || len(buf) != 512 {
			t.Fatalf("got bytesRead=%d len(buf)=%d, want 512", bytesRead, len(buf))
		}
	})

	t.Run("stop_on_nul_false_reads_full_binary_and_skips_chunk_cap", func(t *testing.T) {
		payload := make([]byte, scanStreamMaxHintBytes)
		for i := range payload {
			payload[i] = 'x'
		}
		payload[16] = 0x00
		payload[len(payload)-1] = 0x00

		rr := &recordingReader{r: bytes.NewReader(payload)}
		buf, bytesRead, isBinary, exceeded, err := readStreamForScanInto(rr, nil, 1024*1024, int64(len(payload)), false)
		if err != nil || isBinary || exceeded {
			t.Fatalf("got isBinary=%v exceeded=%v err=%v, want all false/nil", isBinary, exceeded, err)
		}
		if bytesRead != int64(len(payload)) || !bytes.Equal(buf, payload) {
			t.Fatalf("got bytesRead=%d len(buf)=%d, want %d", bytesRead, len(buf), len(payload))
		}
		if len(rr.readSizes) == 0 || rr.readSizes[0] <= scanStreamChunkBytes {
			t.Fatalf("expected stopOnNul=false first read to exceed %d via hint pre-allocation, got readSizes=%v", scanStreamChunkBytes, rr.readSizes)
		}
	})

	t.Run("max_bytes_zero_and_negative", func(t *testing.T) {
		for _, maxBytes := range []int64{0, -10} {
			buf, bytesRead, isBinary, exceeded, err := readStreamForScanInto(bytes.NewReader(nil), nil, maxBytes, 0, true)
			if err != nil || isBinary || exceeded || bytesRead != 0 || len(buf) != 0 {
				t.Fatalf("maxBytes=%d empty: len=%d bytesRead=%d isBinary=%v exceeded=%v err=%v", maxBytes, len(buf), bytesRead, isBinary, exceeded, err)
			}

			buf, bytesRead, isBinary, exceeded, err = readStreamForScanInto(bytes.NewReader([]byte{0x00, 'a'}), nil, maxBytes, 2, true)
			if err != nil || isBinary || !exceeded || bytesRead != 1 || len(buf) != 1 {
				t.Fatalf("maxBytes=%d non-empty: len=%d bytesRead=%d isBinary=%v exceeded=%v err=%v", maxBytes, len(buf), bytesRead, isBinary, exceeded, err)
			}
		}
	})

	t.Run("scratch_buffer_reuse", func(t *testing.T) {
		scratch := make([]byte, 0, 16*1024)
		origPtr := &scratch[:1][0]

		b1, n1, isBin1, exc1, err := readStreamForScanInto(bytes.NewReader([]byte{'h', 'i', 0x00, 'x'}), scratch, 64*1024, 4, true)
		if err != nil || !isBin1 || exc1 || n1 != 4 || &b1[0] != origPtr {
			t.Fatalf("first read: n=%d isBin=%v exc=%v err=%v reused=%v", n1, isBin1, exc1, err, len(b1) > 0 && &b1[0] == origPtr)
		}

		text := []byte("plain text content")
		b2, n2, isBin2, exc2, err := readStreamForScanInto(bytes.NewReader(text), b1, 64*1024, int64(len(text)), true)
		if err != nil || isBin2 || exc2 || n2 != int64(len(text)) || !bytes.Equal(b2, text) || &b2[0] != origPtr {
			t.Fatalf("second read: n=%d isBin=%v exc=%v err=%v reused=%v", n2, isBin2, exc2, err, len(b2) > 0 && &b2[0] == origPtr)
		}
	})
}
