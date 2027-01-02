package main

import (
	"bytes"
	"strconv"
	"strings"
)

func decimalIntLen(n int) int {
	if n == 0 {
		return 1
	}
	length := 0
	var u uint64
	if n < 0 {
		length = 1
		u = uint64(-n)
	} else {
		u = uint64(n)
	}
	for u > 0 {
		length++
		u /= 10
	}
	return length
}

// readSmartFullHeaderLen returns the exact byte length of
// "=== <rel> (<lineCount> lines, <dataLen> bytes) ===\n".
func readSmartFullHeaderLen(rel string, lineCount, dataLen int) int {
	return len(rel) + decimalIntLen(lineCount) + decimalIntLen(dataLen) + 26
}

func writeReadSmartFullHeader(b *strings.Builder, rel string, lineCount, dataLen int) {
	var numBuf [24]byte
	b.WriteString("=== ")
	b.WriteString(rel)
	b.WriteString(" (")
	b.Write(strconv.AppendInt(numBuf[:0], int64(lineCount), 10))
	b.WriteString(" lines, ")
	b.Write(strconv.AppendInt(numBuf[:0], int64(dataLen), 10))
	b.WriteString(" bytes) ===\n")
}

// readSmartMissingHeaderLen returns the exact byte length of
// "=== <rel> [not found] ===\n".
func readSmartMissingHeaderLen(rel string) int {
	return len(rel) + 21
}

func writeReadSmartMissingHeader(b *strings.Builder, rel string) {
	b.WriteString("=== ")
	b.WriteString(rel)
	b.WriteString(" [not found] ===\n")
}

// numberedLinePrefixBytes returns the exact byte length of compact "<n>: "
// line prefixes for [startLine, startLine+lineCount-1].
func numberedLinePrefixBytes(startLine, lineCount int) int {
	if lineCount <= 0 {
		return 0
	}
	endLine := startLine + lineCount - 1
	total := lineCount * 2 // ": " per line
	if startLine <= 0 {
		for n := startLine; n <= endLine && n <= 0; n++ {
			total += decimalIntLen(n)
		}
		if endLine <= 0 {
			return total
		}
		startLine = 1
	}
	digits := 1
	lo := 1
	for lo <= endLine {
		hi := lo*10 - 1
		if hi < lo { // int overflow guard
			hi = endLine
		}
		segLo := max(startLine, lo)
		segHi := min(endLine, hi)
		if segLo <= segHi {
			total += (segHi - segLo + 1) * digits
		}
		if hi >= endLine {
			break
		}
		lo *= 10
		digits++
	}
	return total
}

// numberedLinesByteLen returns the exact byte length of formatNumberedLines(lines, 1)
// where lines = strings.Split(string(data), "\n"), dataLen = len(data), and lineCount = len(lines).
func numberedLinesByteLen(dataLen, lineCount int) int {
	if lineCount <= 0 {
		return 0
	}
	return dataLen + numberedLinePrefixBytes(1, lineCount)
}

// formatLinePrefix formats a compact unpadded line number followed by ": "
// into the caller-supplied stack buffer without heap allocation.
func formatLinePrefix(buf *[24]byte, lineNum int) []byte {
	num := strconv.AppendInt(buf[:0], int64(lineNum), 10)
	return append(num, ':', ' ')
}

func appendNumberedLines(b *strings.Builder, lines []string, startLine int) {
	var buf [24]byte
	for i, l := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.Write(formatLinePrefix(&buf, startLine+i))
		b.WriteString(l)
	}
}

func appendNumberedLinesFromBytes(b *strings.Builder, data []byte, startLine int) {
	var buf [24]byte
	lineNum := startLine
	start := 0
	for {
		if lineNum > startLine {
			b.WriteByte('\n')
		}
		b.Write(formatLinePrefix(&buf, lineNum))
		idx := bytes.IndexByte(data[start:], '\n')
		if idx < 0 {
			b.Write(data[start:])
			return
		}
		b.Write(data[start : start+idx])
		start += idx + 1
		lineNum++
	}
}

func formatNumberedLines(lines []string, startLine int) string {
	if len(lines) == 0 {
		return ""
	}
	total := len(lines) - 1 + numberedLinePrefixBytes(startLine, len(lines))
	for _, l := range lines {
		total += len(l)
	}
	var b strings.Builder
	b.Grow(total)
	appendNumberedLines(&b, lines, startLine)
	return b.String()
}

type readSmartOptions struct {
	MaxLines  int
	MaxBytes  int
	HeadLines int
	TailLines int
	Symbols   bool
	Optional  bool
}

type readSmartEntry struct {
	Rel           string
	Data          []byte
	pooledBuf     *[]byte
	pooledTailBuf *[]byte
	Missing       bool
	Bounded       bool
	ByteSize      int64
	HeadBytes     []byte
	HeadCount     int
	TailBytes     []byte
	TailCount     int
	HeadLines     []string
	TailLines     []string
	Lines         []string
	LineCount     int
	Symbols       []symbolInfo
	pooledSyms    *[]symbolInfo
	SymbolsReady  bool
}

func (e *readSmartEntry) release() {
	if e.pooledSyms != nil {
		putSymbolScratch(e.pooledSyms)
		e.pooledSyms = nil
		e.Symbols = nil
		e.SymbolsReady = false
	}
	if e.pooledBuf != nil {
		putReadSmartBuf(e.pooledBuf)
		e.pooledBuf = nil
		e.Data = nil
		e.HeadBytes = nil
		e.HeadCount = 0
		e.Symbols = nil
	}
	if e.pooledTailBuf != nil {
		putReadSmartBuf(e.pooledTailBuf)
		e.pooledTailBuf = nil
		e.TailBytes = nil
		e.TailCount = 0
	}
}

func normalizeReadSmartOptions(opts readSmartOptions) readSmartOptions {
	if opts.MaxLines <= 0 {
		opts.MaxLines = 250
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = 8200
	}
	if opts.HeadLines <= 0 {
		opts.HeadLines = 30
	}
	if opts.TailLines <= 0 {
		opts.TailLines = 15
	}
	return opts
}

// extractFirstNLinesFromBytes returns the first n elements of strings.Split(string(data), "\n")
// without converting the entire byte slice to a string or splitting all lines.
func extractFirstNLinesFromBytes(data []byte, n int) []string {
	if n <= 0 {
		return nil
	}
	out := make([]string, 0, min(n, 64))
	start := 0
	for len(out) < n {
		idx := bytes.IndexByte(data[start:], '\n')
		if idx < 0 {
			out = append(out, string(data[start:]))
			break
		}
		out = append(out, string(data[start:start+idx]))
		start += idx + 1
	}
	return out
}

// extractLastNLinesFromBytes returns the last n elements of strings.Split(string(data), "\n")
// without converting the entire byte slice to a string or splitting all lines.
func extractLastNLinesFromBytes(data []byte, n int) []string {
	if n <= 0 {
		return nil
	}
	pos := len(data)
	found := 0
	start := 0
	for pos > 0 {
		idx := bytes.LastIndexByte(data[:pos], '\n')
		if idx < 0 {
			start = 0
			break
		}
		found++
		if found == n {
			start = idx + 1
			break
		}
		pos = idx
	}
	return strings.Split(string(data[start:]), "\n")
}

// extractBoundedHeadLines extracts up to maxLines lines from a prefix window of a larger file.
// When truncatedEnd is true and at least one newline is present, the trailing incomplete line
// fragment is omitted.
func extractBoundedHeadLines(headBuf []byte, maxLines int, truncatedEnd bool) []string {
	if maxLines <= 0 || len(headBuf) == 0 {
		return nil
	}
	out := make([]string, 0, min(maxLines, 64))
	start := 0
	for len(out) < maxLines {
		idx := bytes.IndexByte(headBuf[start:], '\n')
		if idx < 0 {
			if !truncatedEnd || len(out) == 0 {
				out = append(out, string(headBuf[start:]))
			}
			break
		}
		out = append(out, string(headBuf[start:start+idx]))
		start += idx + 1
		if start == len(headBuf) {
			break
		}
	}
	return out
}

// extractBoundedTailLines extracts up to maxLines complete lines from a suffix window of a file.
// When partialStart is true, bytes up to and including the first newline are discarded because
// the suffix window started mid-line.
func extractBoundedTailLines(tailBuf []byte, partialStart bool, maxLines int) []string {
	if maxLines <= 0 || len(tailBuf) == 0 {
		return nil
	}
	if partialStart {
		idx := bytes.IndexByte(tailBuf, '\n')
		if idx < 0 {
			return nil
		}
		tailBuf = tailBuf[idx+1:]
	}
	if len(tailBuf) > 0 && tailBuf[len(tailBuf)-1] == '\n' {
		tailBuf = tailBuf[:len(tailBuf)-1]
	}
	if len(tailBuf) == 0 {
		return nil
	}
	return extractLastNLinesFromBytes(tailBuf, maxLines)
}

// trimLastNLinesBytes returns the suffix of data containing the last n lines
// (matching extractLastNLinesFromBytes) along with the exact line count, without allocating.
func trimLastNLinesBytes(data []byte, n int) ([]byte, int) {
	if n <= 0 {
		return nil, 0
	}
	pos := len(data)
	found := 0
	start := 0
	for pos > 0 {
		idx := bytes.LastIndexByte(data[:pos], '\n')
		if idx < 0 {
			start = 0
			break
		}
		found++
		if found == n {
			start = idx + 1
			return data[start:], n
		}
		pos = idx
	}
	return data[start:], found + 1
}

// trimBoundedHeadBytes returns the prefix of headBuf containing up to maxLines lines
// (matching extractBoundedHeadLines) along with the exact line count, without allocating.
func trimBoundedHeadBytes(headBuf []byte, maxLines int, truncatedEnd bool) ([]byte, int) {
	if maxLines <= 0 || len(headBuf) == 0 {
		return nil, 0
	}
	start := 0
	end := 0
	count := 0
	for count < maxLines {
		idx := bytes.IndexByte(headBuf[start:], '\n')
		if idx < 0 {
			if !truncatedEnd || count == 0 {
				count++
				end = len(headBuf)
			}
			break
		}
		count++
		end = start + idx
		start += idx + 1
		if start == len(headBuf) {
			break
		}
	}
	return headBuf[:end], count
}

// trimBoundedTailBytes returns the trimmed suffix of tailBuf containing up to maxLines complete lines
// (matching extractBoundedTailLines) along with the exact line count, without allocating.
func trimBoundedTailBytes(tailBuf []byte, partialStart bool, maxLines int) ([]byte, int) {
	if maxLines <= 0 || len(tailBuf) == 0 {
		return nil, 0
	}
	if partialStart {
		idx := bytes.IndexByte(tailBuf, '\n')
		if idx < 0 {
			return nil, 0
		}
		tailBuf = tailBuf[idx+1:]
	}
	if len(tailBuf) > 0 && tailBuf[len(tailBuf)-1] == '\n' {
		tailBuf = tailBuf[:len(tailBuf)-1]
	}
	if len(tailBuf) == 0 {
		return nil, 0
	}
	return trimLastNLinesBytes(tailBuf, maxLines)
}

func appendBoundedNumberedLinesAt(b *strings.Builder, lines []string, startLine, maxBytes int) {
	var buf [24]byte
	for i, line := range lines {
		prefix := formatLinePrefix(&buf, startLine+i)
		need := len(prefix) + len(line) + 1
		if maxBytes > 0 && b.Len()+need > maxBytes {
			break
		}
		b.Write(prefix)
		b.WriteString(line)
		b.WriteByte('\n')
	}
}

func appendBoundedNumberedLinesFromBytes(b *strings.Builder, data []byte, startLine, maxLines, maxBytes int) {
	if maxLines <= 0 {
		return
	}
	var buf [24]byte
	start := 0
	for i := 0; i < maxLines; i++ {
		idx := bytes.IndexByte(data[start:], '\n')
		var line []byte
		if idx < 0 {
			line = data[start:]
		} else {
			line = data[start : start+idx]
		}
		prefix := formatLinePrefix(&buf, startLine+i)
		need := len(prefix) + len(line) + 1
		if maxBytes > 0 && b.Len()+need > maxBytes {
			break
		}
		b.Write(prefix)
		b.Write(line)
		b.WriteByte('\n')
		if idx < 0 {
			break
		}
		start += idx + 1
	}
}

func appendBoundedUnnumberedLines(b *strings.Builder, lines []string, maxBytes int) {
	for _, line := range lines {
		need := len(line) + 1
		if maxBytes > 0 && b.Len()+need > maxBytes {
			break
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
}

func appendBoundedUnnumberedLinesFromBytes(b *strings.Builder, data []byte, maxLines, maxBytes int) {
	if maxLines <= 0 {
		return
	}
	start := 0
	for i := 0; i < maxLines; i++ {
		idx := bytes.IndexByte(data[start:], '\n')
		var line []byte
		if idx < 0 {
			line = data[start:]
		} else {
			line = data[start : start+idx]
		}
		need := len(line) + 1
		if maxBytes > 0 && b.Len()+need > maxBytes {
			break
		}
		b.Write(line)
		b.WriteByte('\n')
		if idx < 0 {
			break
		}
		start += idx + 1
	}
}

func appendOutlineHeadAndTail(
	b *strings.Builder,
	startLen, share, headEnd int,
	hasTail bool,
	appendHead func(b *strings.Builder, limit int),
	appendTail func(b *strings.Builder, limit int),
) {
	limit := startLen + share
	headLimit := limit
	if hasTail && limit > b.Len() {
		headLimit = b.Len() + ((limit-b.Len())*65)/100
	}
	if headEnd > 0 && limit-b.Len() >= 60 {
		var numBuf [24]byte
		b.WriteString("--- head (1..")
		b.Write(strconv.AppendInt(numBuf[:0], int64(headEnd), 10))
		b.WriteString(") ---\n")
		if appendHead != nil {
			appendHead(b, headLimit)
		}
	}
	if hasTail && limit-b.Len() >= 80 && appendTail != nil {
		appendTail(b, limit)
	}
}

func appendReadSmartBoundedOutline(b *strings.Builder, rel string, byteSize int64, headLines, tailLines []string, share int, opts readSmartOptions) int {
	startLen := b.Len()
	var numBuf [24]byte
	b.WriteString("=== ")
	b.WriteString(rel)
	b.WriteString(" (")
	b.Write(strconv.AppendInt(numBuf[:0], byteSize, 10))
	b.WriteString(" bytes) [outline — use fs.readFn/fs.readLines] ===\n")

	headEnd := min(opts.HeadLines, len(headLines))
	hasTail := opts.TailLines > 0 && len(tailLines) > 0
	appendOutlineHeadAndTail(
		b,
		startLen,
		share,
		headEnd,
		hasTail,
		func(b *strings.Builder, limit int) {
			appendBoundedNumberedLinesAt(b, headLines[:headEnd], 1, limit)
		},
		func(b *strings.Builder, limit int) {
			tailCount := min(opts.TailLines, len(tailLines))
			tailSlice := tailLines[len(tailLines)-tailCount:]
			var tBuf [24]byte
			b.WriteString("--- tail (last ")
			b.Write(strconv.AppendInt(tBuf[:0], int64(tailCount), 10))
			b.WriteString(" lines) ---\n")
			appendBoundedUnnumberedLines(b, tailSlice, limit)
		},
	)
	return b.Len() - startLen
}

func appendReadSmartSymbolsBlock(b *strings.Builder, syms []symbolInfo, startLen, share, limit int, partial bool) {
	var numBuf [24]byte
	symLimit := startLen + (share*60)/100
	if symLimit < b.Len()+120 {
		symLimit = limit
	}
	b.WriteString("symbols (")
	b.Write(strconv.AppendInt(numBuf[:0], int64(len(syms)), 10))
	if partial {
		b.WriteString("+ from head prefix")
	}
	b.WriteString("):\n")
	var lineBuf, endBuf [24]byte
	written := 0
	for _, sym := range syms {
		lineNum := strconv.AppendInt(lineBuf[:0], int64(sym.Line), 10)
		endNum := strconv.AppendInt(endBuf[:0], int64(sym.EndLine), 10)
		var displayLen int
		if sym.Receiver != "" {
			displayLen = len(sym.Receiver) + 1 + len(sym.Name)
		} else {
			displayLen = len(sym.Name) + len(sym.Signature)
		}
		// "  " (2) + sym.Kind + " " (1) + display + " (" (2) + lineNum + "-" (1) + endNum + ")\n" (2)
		need := 8 + len(sym.Kind) + displayLen + len(lineNum) + len(endNum)
		if b.Len()+need > symLimit && written > 0 {
			b.WriteString("  ... (+")
			b.Write(strconv.AppendInt(numBuf[:0], int64(len(syms)-written), 10))
			if partial {
				b.WriteString("+")
			}
			b.WriteString(" more symbols)\n")
			break
		}
		b.WriteString("  ")
		b.WriteString(sym.Kind)
		b.WriteByte(' ')
		if sym.Receiver != "" {
			b.WriteString(sym.Receiver)
			b.WriteByte('.')
			b.WriteString(sym.Name)
		} else {
			b.WriteString(sym.Name)
			b.WriteString(sym.Signature)
		}
		b.WriteString(" (")
		b.Write(lineNum)
		b.WriteByte('-')
		b.Write(endNum)
		b.WriteString(")\n")
		written++
	}
}

func appendReadSmartBoundedOutlineFromBytes(b *strings.Builder, rel string, byteSize int64, headBytes []byte, headCount int, tailBytes []byte, tailCount int, share int, opts readSmartOptions) int {
	return appendReadSmartBoundedOutlineWithSymbolsFromBytes(b, rel, byteSize, headBytes, headCount, tailBytes, tailCount, nil, share, opts)
}

func appendReadSmartBoundedOutlineWithSymbolsFromBytes(b *strings.Builder, rel string, byteSize int64, headBytes []byte, headCount int, tailBytes []byte, tailCount int, syms []symbolInfo, share int, opts readSmartOptions) int {
	startLen := b.Len()
	limit := startLen + share
	var numBuf [24]byte
	b.WriteString("=== ")
	b.WriteString(rel)
	b.WriteString(" (")
	b.Write(strconv.AppendInt(numBuf[:0], byteSize, 10))
	b.WriteString(" bytes) [outline — use fs.readFn/fs.readLines] ===\n")

	if opts.Symbols && len(syms) > 0 {
		appendReadSmartSymbolsBlock(b, syms, startLen, share, limit, true)
		if opts.HeadLines > 0 && headCount > 0 && limit-b.Len() >= 120 {
			headEnd := min(opts.HeadLines, headCount)
			b.WriteString("--- head (1..")
			b.Write(strconv.AppendInt(numBuf[:0], int64(headEnd), 10))
			b.WriteString(") ---\n")
			appendBoundedNumberedLinesFromBytes(b, headBytes, 1, headEnd, limit)
		}
		return b.Len() - startLen
	}

	headEnd := min(opts.HeadLines, headCount)
	hasTail := opts.TailLines > 0 && tailCount > 0
	appendOutlineHeadAndTail(
		b,
		startLen,
		share,
		headEnd,
		hasTail,
		func(b *strings.Builder, limit int) {
			appendBoundedNumberedLinesFromBytes(b, headBytes, 1, headEnd, limit)
		},
		func(b *strings.Builder, limit int) {
			tc := tailCount
			tb := tailBytes
			if tc > opts.TailLines {
				tb, tc = trimLastNLinesBytes(tb, opts.TailLines)
			}
			var tBuf [24]byte
			b.WriteString("--- tail (last ")
			b.Write(strconv.AppendInt(tBuf[:0], int64(tc), 10))
			b.WriteString(" lines) ---\n")
			appendBoundedUnnumberedLinesFromBytes(b, tb, tc, limit)
		},
	)
	return b.Len() - startLen
}

func formatReadSmartBoundedOutline(rel string, byteSize int64, headLines, tailLines []string, share int, opts readSmartOptions) string {
	var b strings.Builder
	appendReadSmartBoundedOutline(&b, rel, byteSize, headLines, tailLines, share, opts)
	return b.String()
}

func appendReadSmartOutlineFromBytes(b *strings.Builder, rel string, data []byte, lineCount, share int, opts readSmartOptions) int {
	startLen := b.Len()
	var numBuf [24]byte
	b.WriteString("=== ")
	b.WriteString(rel)
	b.WriteString(" (")
	b.Write(strconv.AppendInt(numBuf[:0], int64(lineCount), 10))
	b.WriteString(" lines, ")
	b.Write(strconv.AppendInt(numBuf[:0], int64(len(data)), 10))
	b.WriteString(" bytes) [outline — use fs.readFn/fs.readLines] ===\n")

	headEnd := min(opts.HeadLines, lineCount)
	hasTail := opts.TailLines > 0 && lineCount > headEnd
	appendOutlineHeadAndTail(
		b,
		startLen,
		share,
		headEnd,
		hasTail,
		func(b *strings.Builder, limit int) {
			appendBoundedNumberedLinesFromBytes(b, data, 1, headEnd, limit)
		},
		func(b *strings.Builder, limit int) {
			tailStart := max(lineCount-opts.TailLines, headEnd, 0)
			if tailStart < lineCount {
				tailCount := lineCount - tailStart
				tailData, _ := trimLastNLinesBytes(data, tailCount)
				var tBuf [24]byte
				b.WriteString("--- tail (")
				b.Write(strconv.AppendInt(tBuf[:0], int64(tailStart+1), 10))
				b.WriteString("..")
				b.Write(strconv.AppendInt(tBuf[:0], int64(lineCount), 10))
				b.WriteString(") ---\n")
				appendBoundedNumberedLinesFromBytes(b, tailData, tailStart+1, tailCount, limit)
			}
		},
	)
	return b.Len() - startLen
}

func formatReadSmartOutlineFromBytes(rel string, data []byte, lineCount, share int, opts readSmartOptions) string {
	var b strings.Builder
	appendReadSmartOutlineFromBytes(&b, rel, data, lineCount, share, opts)
	return b.String()
}

func appendReadSmartOutlineWithSymbolsFrom(b *strings.Builder, rel, text string, data []byte, lines []string, lineCount int, precomputedSyms []symbolInfo, symsReady bool, byteSize, share int, opts readSmartOptions) int {
	if lines != nil {
		lineCount = len(lines)
	}
	startLen := b.Len()
	limit := startLen + share
	var numBuf [24]byte
	b.WriteString("=== ")
	b.WriteString(rel)
	b.WriteString(" (")
	b.Write(strconv.AppendInt(numBuf[:0], int64(lineCount), 10))
	b.WriteString(" lines, ")
	b.Write(strconv.AppendInt(numBuf[:0], int64(byteSize), 10))
	b.WriteString(" bytes) [outline — use fs.readFn/fs.readLines] ===\n")

	var syms []symbolInfo
	if opts.Symbols {
		if symsReady {
			syms = precomputedSyms
		} else {
			syms = extractSymbolsWithText(rel, text, lines)
		}
	}

	if len(syms) > 0 {
		appendReadSmartSymbolsBlock(b, syms, startLen, share, limit, false)
		if opts.HeadLines > 0 && limit-b.Len() >= 120 {
			headEnd := min(opts.HeadLines, lineCount)
			b.WriteString("--- head (1..")
			b.Write(strconv.AppendInt(numBuf[:0], int64(headEnd), 10))
			b.WriteString(") ---\n")
			if lines != nil {
				appendBoundedNumberedLinesAt(b, lines[:headEnd], 1, limit)
			} else {
				appendBoundedNumberedLinesFromBytes(b, data, 1, headEnd, limit)
			}
		}
		return b.Len() - startLen
	}

	headEnd := min(opts.HeadLines, lineCount)
	hasTail := opts.TailLines > 0 && lineCount > headEnd
	appendOutlineHeadAndTail(
		b,
		startLen,
		share,
		headEnd,
		hasTail,
		func(b *strings.Builder, limit int) {
			if lines != nil {
				appendBoundedNumberedLinesAt(b, lines[:headEnd], 1, limit)
			} else {
				appendBoundedNumberedLinesFromBytes(b, data, 1, headEnd, limit)
			}
		},
		func(b *strings.Builder, limit int) {
			tailStart := max(lineCount-opts.TailLines, headEnd, 0)
			if tailStart < lineCount {
				var tBuf [24]byte
				b.WriteString("--- tail (")
				b.Write(strconv.AppendInt(tBuf[:0], int64(tailStart+1), 10))
				b.WriteString("..")
				b.Write(strconv.AppendInt(tBuf[:0], int64(lineCount), 10))
				b.WriteString(") ---\n")
				if lines != nil {
					appendBoundedNumberedLinesAt(b, lines[tailStart:], tailStart+1, limit)
				} else {
					tailCount := lineCount - tailStart
					tailData, _ := trimLastNLinesBytes(data, tailCount)
					appendBoundedNumberedLinesFromBytes(b, tailData, tailStart+1, tailCount, limit)
				}
			}
		},
	)
	return b.Len() - startLen
}

func formatReadSmartOutlineWithSymbolsFrom(rel, text string, data []byte, lines []string, lineCount int, precomputedSyms []symbolInfo, symsReady bool, byteSize, share int, opts readSmartOptions) string {
	var b strings.Builder
	appendReadSmartOutlineWithSymbolsFrom(&b, rel, text, data, lines, lineCount, precomputedSyms, symsReady, byteSize, share, opts)
	return b.String()
}

type readSmartPrepared struct {
	entry         readSmartEntry
	lineCount     int
	fullHeaderLen int
	fullBodyLen   int
	isSmall       bool
}

func prepareReadSmartEntry(e readSmartEntry, opts readSmartOptions) (readSmartPrepared, int) {
	if e.Missing {
		hdrLen := readSmartMissingHeaderLen(e.Rel)
		return readSmartPrepared{entry: e, fullHeaderLen: hdrLen, isSmall: true}, hdrLen
	}
	if e.Bounded {
		return readSmartPrepared{entry: e, isSmall: false}, 0
	}
	lineCount := e.LineCount
	if lineCount <= 0 {
		lineCount = bytes.Count(e.Data, []byte{'\n'}) + 1
	}
	hdrLen := readSmartFullHeaderLen(e.Rel, lineCount, len(e.Data))
	bodyLen := numberedLinesByteLen(len(e.Data), lineCount)
	small := lineCount <= opts.MaxLines
	return readSmartPrepared{
		entry:         e,
		lineCount:     lineCount,
		fullHeaderLen: hdrLen,
		fullBodyLen:   bodyLen,
		isSmall:       small,
	}, hdrLen + bodyLen + 1
}

func computeReadSmartShare(remaining, totalFiles, idx int) int {
	filesLeft := totalFiles - idx
	if filesLeft <= 0 {
		return 0
	}
	share := remaining / filesLeft
	if totalFiles == 1 {
		share = remaining
	} else if share < 400 && remaining >= 400 {
		share = 400
	}
	share = max(min(share, remaining), 0)
	return share
}

func formatReadSmartFull(prep []readSmartPrepared, totalFullBytes int) string {
	var b strings.Builder
	b.Grow(totalFullBytes)
	for _, p := range prep {
		if p.entry.Missing {
			writeReadSmartMissingHeader(&b, p.entry.Rel)
			continue
		}
		writeReadSmartFullHeader(&b, p.entry.Rel, p.lineCount, len(p.entry.Data))
		if p.entry.Lines != nil {
			appendNumberedLines(&b, p.entry.Lines, 1)
		} else {
			appendNumberedLinesFromBytes(&b, p.entry.Data, 1)
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func appendReadSmartSection(b *strings.Builder, p readSmartPrepared, share int, opts readSmartOptions) int {
	if p.entry.Missing {
		writeReadSmartMissingHeader(b, p.entry.Rel)
		return p.fullHeaderLen
	}
	if p.entry.Bounded {
		if p.entry.HeadLines != nil || p.entry.TailLines != nil {
			return appendReadSmartBoundedOutline(b, p.entry.Rel, p.entry.ByteSize, p.entry.HeadLines, p.entry.TailLines, share, opts)
		}
		return appendReadSmartBoundedOutlineWithSymbolsFromBytes(b, p.entry.Rel, p.entry.ByteSize, p.entry.HeadBytes, p.entry.HeadCount, p.entry.TailBytes, p.entry.TailCount, p.entry.Symbols, share, opts)
	}
	if p.isSmall && p.fullHeaderLen+p.fullBodyLen+1 <= share {
		writeReadSmartFullHeader(b, p.entry.Rel, p.lineCount, len(p.entry.Data))
		if p.entry.Lines != nil {
			appendNumberedLines(b, p.entry.Lines, 1)
		} else {
			appendNumberedLinesFromBytes(b, p.entry.Data, 1)
		}
		b.WriteByte('\n')
		return p.fullHeaderLen + p.fullBodyLen + 1
	}

	if opts.Symbols && supportsSymbolExtraction(p.entry.Rel) {
		syms := p.entry.Symbols
		symsReady := p.entry.SymbolsReady
		if !symsReady {
			symPtr := getSymbolScratch()
			defer putSymbolScratch(symPtr)
			syms = extractSymbolsFromBytesInto(p.entry.Rel, p.entry.Data, *symPtr)
			*symPtr = syms
			symsReady = true
		}
		return appendReadSmartOutlineWithSymbolsFrom(b, p.entry.Rel, "", p.entry.Data, p.entry.Lines, p.lineCount, syms, symsReady, len(p.entry.Data), share, opts)
	}
	return appendReadSmartOutlineFromBytes(b, p.entry.Rel, p.entry.Data, p.lineCount, share, opts)
}
