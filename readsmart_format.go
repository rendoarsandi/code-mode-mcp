package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// numberedPrefixExtraBytes returns the total extra width beyond 4 digits for
// "%4d" line numbers in [startLine, startLine+lineCount-1].
func numberedPrefixExtraBytes(startLine, lineCount int) int {
	if lineCount <= 0 {
		return 0
	}
	endLine := startLine + lineCount - 1
	extra := 0
	for threshold := 10000; threshold <= endLine; threshold *= 10 {
		first := max(startLine, threshold)
		extra += endLine - first + 1
		if threshold > endLine/10 {
			break
		}
	}
	return extra
}

// numberedLinesByteLen returns the exact byte length of formatNumberedLines(lines, 1)
// where lines = strings.Split(string(data), "\n"), dataLen = len(data), and lineCount = len(lines).
func numberedLinesByteLen(dataLen, lineCount int) int {
	if lineCount <= 0 {
		return 0
	}
	return dataLen + lineCount*6 + numberedPrefixExtraBytes(1, lineCount)
}

// formatLinePrefix formats a 4-column right-aligned line number followed by ": "
// into the caller-supplied stack buffer without heap allocation.
func formatLinePrefix(buf *[24]byte, lineNum int) []byte {
	num := strconv.AppendInt(buf[:0], int64(lineNum), 10)
	if len(num) < 4 {
		pad := 4 - len(num)
		copy(buf[pad:pad+len(num)], num)
		for i := range pad {
			buf[i] = ' '
		}
		num = buf[:4]
	}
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

func formatNumberedLines(lines []string, startLine int) string {
	if len(lines) == 0 {
		return ""
	}
	total := len(lines)*7 - 1 + numberedPrefixExtraBytes(startLine, len(lines))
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
	Rel          string
	Data         []byte
	Missing      bool
	Bounded      bool
	ByteSize     int64
	HeadLines    []string
	TailLines    []string
	Lines        []string
	Symbols      []symbolInfo
	SymbolsReady bool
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

func appendOutlineHeadAndTail(
	b *strings.Builder,
	share, headEnd int,
	hasTail bool,
	getHeadLines func() []string,
	appendTail func(b *strings.Builder, share int),
) {
	headLimit := share
	if hasTail && share > b.Len() {
		headLimit = b.Len() + ((share-b.Len())*65)/100
	}
	if headEnd > 0 && share-b.Len() >= 60 {
		fmt.Fprintf(b, "--- head (1..%d) ---\n", headEnd)
		appendBoundedNumberedLinesAt(b, getHeadLines(), 1, headLimit)
	}
	if hasTail && share-b.Len() >= 80 && appendTail != nil {
		appendTail(b, share)
	}
}

func formatReadSmartBoundedOutline(rel string, byteSize int64, headLines, tailLines []string, share int, opts readSmartOptions) string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== %s (%d bytes) [outline — use fs.readFn/fs.readLines] ===\n", rel, byteSize)

	headEnd := min(opts.HeadLines, len(headLines))
	hasTail := opts.TailLines > 0 && len(tailLines) > 0
	appendOutlineHeadAndTail(
		&b,
		share,
		headEnd,
		hasTail,
		func() []string { return headLines[:headEnd] },
		func(b *strings.Builder, share int) {
			tailCount := min(opts.TailLines, len(tailLines))
			tailSlice := tailLines[len(tailLines)-tailCount:]
			fmt.Fprintf(b, "--- tail (last %d lines) ---\n", tailCount)
			appendBoundedUnnumberedLines(b, tailSlice, share)
		},
	)
	return b.String()
}

func formatReadSmartOutlineFromBytes(rel string, data []byte, lineCount, share int, opts readSmartOptions) string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== %s (%d lines, %d bytes) [outline — use fs.readFn/fs.readLines] ===\n", rel, lineCount, len(data))

	headEnd := min(opts.HeadLines, lineCount)
	hasTail := opts.TailLines > 0 && lineCount > headEnd
	appendOutlineHeadAndTail(
		&b,
		share,
		headEnd,
		hasTail,
		func() []string { return extractFirstNLinesFromBytes(data, headEnd) },
		func(b *strings.Builder, share int) {
			tailStart := max(lineCount-opts.TailLines, headEnd, 0)
			if tailStart < lineCount {
				tailLines := extractLastNLinesFromBytes(data, lineCount-tailStart)
				fmt.Fprintf(b, "--- tail (%d..%d) ---\n", tailStart+1, lineCount)
				appendBoundedNumberedLinesAt(b, tailLines, tailStart+1, share)
			}
		},
	)
	return b.String()
}

func formatReadSmartOutlineWithSymbols(rel, text string, lines []string, precomputedSyms []symbolInfo, symsReady bool, byteSize, share int, opts readSmartOptions) string {
	return formatReadSmartOutlineWithSymbolsFrom(rel, text, nil, lines, len(lines), precomputedSyms, symsReady, byteSize, share, opts)
}

func formatReadSmartOutlineWithSymbolsFrom(rel, text string, data []byte, lines []string, lineCount int, precomputedSyms []symbolInfo, symsReady bool, byteSize, share int, opts readSmartOptions) string {
	if lines != nil {
		lineCount = len(lines)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "=== %s (%d lines, %d bytes) [outline — use fs.readFn/fs.readLines] ===\n", rel, lineCount, byteSize)

	var syms []symbolInfo
	if opts.Symbols {
		if symsReady {
			syms = precomputedSyms
		} else {
			syms = extractSymbolsWithText(rel, text, lines)
		}
	}

	if len(syms) > 0 {
		symLimit := (share * 60) / 100
		if symLimit < b.Len()+120 {
			symLimit = share
		}
		fmt.Fprintf(&b, "symbols (%d):\n", len(syms))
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
				fmt.Fprintf(&b, "  ... (+%d more symbols)\n", len(syms)-written)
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
		if opts.HeadLines > 0 && share-b.Len() >= 120 {
			headEnd := min(opts.HeadLines, lineCount)
			fmt.Fprintf(&b, "--- head (1..%d) ---\n", headEnd)
			var headLines []string
			if lines != nil {
				headLines = lines[:headEnd]
			} else {
				headLines = extractFirstNLinesFromBytes(data, headEnd)
			}
			appendBoundedNumberedLinesAt(&b, headLines, 1, share)
		}
		return b.String()
	}

	headEnd := min(opts.HeadLines, lineCount)
	hasTail := opts.TailLines > 0 && lineCount > headEnd
	appendOutlineHeadAndTail(
		&b,
		share,
		headEnd,
		hasTail,
		func() []string {
			if lines != nil {
				return lines[:headEnd]
			}
			return extractFirstNLinesFromBytes(data, headEnd)
		},
		func(b *strings.Builder, share int) {
			tailStart := max(lineCount-opts.TailLines, headEnd, 0)
			if tailStart < lineCount {
				var tailLines []string
				if lines != nil {
					tailLines = lines[tailStart:]
				} else {
					tailLines = extractLastNLinesFromBytes(data, lineCount-tailStart)
				}
				fmt.Fprintf(b, "--- tail (%d..%d) ---\n", tailStart+1, lineCount)
				appendBoundedNumberedLinesAt(b, tailLines, tailStart+1, share)
			}
		},
	)
	return b.String()
}

type readSmartPrepared struct {
	entry       readSmartEntry
	lineCount   int
	fullHeader  string
	fullBodyLen int
	isSmall     bool
}

func prepareReadSmartEntry(e readSmartEntry, opts readSmartOptions) (readSmartPrepared, int) {
	if e.Missing {
		hdr := fmt.Sprintf("=== %s [not found] ===\n", e.Rel)
		return readSmartPrepared{entry: e, fullHeader: hdr, isSmall: true}, len(hdr)
	}
	if e.Bounded {
		return readSmartPrepared{entry: e, isSmall: false}, 0
	}
	lineCount := bytes.Count(e.Data, []byte{'\n'}) + 1
	hdr := fmt.Sprintf("=== %s (%d lines, %d bytes) ===\n", e.Rel, lineCount, len(e.Data))
	bodyLen := numberedLinesByteLen(len(e.Data), lineCount)
	small := lineCount <= opts.MaxLines
	return readSmartPrepared{
		entry:       e,
		lineCount:   lineCount,
		fullHeader:  hdr,
		fullBodyLen: bodyLen,
		isSmall:     small,
	}, len(hdr) + bodyLen + 1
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
		b.WriteString(p.fullHeader)
		if !p.entry.Missing {
			lines := p.entry.Lines
			if lines == nil {
				lines = strings.Split(string(p.entry.Data), "\n")
			}
			appendNumberedLines(&b, lines, 1)
			b.WriteByte('\n')
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func appendReadSmartSection(b *strings.Builder, p readSmartPrepared, share int, opts readSmartOptions) int {
	if p.entry.Missing {
		b.WriteString(p.fullHeader)
		return len(p.fullHeader)
	}
	if p.entry.Bounded {
		sec := formatReadSmartBoundedOutline(p.entry.Rel, p.entry.ByteSize, p.entry.HeadLines, p.entry.TailLines, share, opts)
		b.WriteString(sec)
		if !strings.HasSuffix(sec, "\n") {
			b.WriteByte('\n')
		}
		return len(sec)
	}
	if p.isSmall && len(p.fullHeader)+p.fullBodyLen+1 <= share {
		lines := p.entry.Lines
		if lines == nil {
			lines = strings.Split(string(p.entry.Data), "\n")
		}
		b.WriteString(p.fullHeader)
		appendNumberedLines(b, lines, 1)
		b.WriteByte('\n')
		return len(p.fullHeader) + p.fullBodyLen + 1
	}

	var sec string
	if opts.Symbols && supportsSymbolExtraction(p.entry.Rel) {
		var text string
		lines := p.entry.Lines
		syms := p.entry.Symbols
		symsReady := p.entry.SymbolsReady
		if !symsReady {
			if strings.EqualFold(filepath.Ext(p.entry.Rel), ".go") {
				if goSyms, ok := extractGoSymbolsFromBytes(p.entry.Rel, p.entry.Data); ok {
					syms = goSyms
					symsReady = true
				} else {
					text = string(p.entry.Data)
					lines = strings.Split(text, "\n")
					syms = extractSymbolsFromLinesNonAST(p.entry.Rel, ".go", lines)
					symsReady = true
				}
			} else {
				text = string(p.entry.Data)
				if lines == nil {
					lines = strings.Split(text, "\n")
				}
			}
		}
		sec = formatReadSmartOutlineWithSymbolsFrom(p.entry.Rel, text, p.entry.Data, lines, p.lineCount, syms, symsReady, len(p.entry.Data), share, opts)
	} else {
		sec = formatReadSmartOutlineFromBytes(p.entry.Rel, p.entry.Data, p.lineCount, share, opts)
	}
	b.WriteString(sec)
	if !strings.HasSuffix(sec, "\n") {
		b.WriteByte('\n')
	}
	return len(sec)
}
