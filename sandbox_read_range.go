package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"

	"github.com/dop251/goja"

	"code-mode-mcp/internal/safepath"
)

const (
	readRangeBufSize        = 32 * 1024
	maxLineRangeInitialGrow = 64 * 1024
)

type lineRangeFormat uint8

const (
	lineRangePlain           lineRangeFormat = iota
	lineRangeNumbered                        // "<n>: " prefix matching formatLinePrefix
	lineRangeCompactNumbered                 // "<n>:" prefix matching linePrefixCounter
)

func writeLineRangePrefix(b *strings.Builder, buf *[24]byte, format lineRangeFormat, lineNum int) {
	switch format {
	case lineRangeNumbered:
		b.Write(formatLinePrefix(buf, lineNum))
	case lineRangeCompactNumbered:
		num := strconv.AppendInt(buf[:0], int64(lineNum), 10)
		b.Write(append(num, ':'))
	}
}

func estimateLineRangeGrow(firstFragLen, startLine, endLine int, hasEnd bool, format lineRangeFormat) int {
	if !hasEnd || endLine < startLine {
		return 0
	}
	numLines := endLine - startLine + 1
	if numLines <= 0 {
		return 0
	}
	overhead := 1 // '\n'
	switch format {
	case lineRangeNumbered:
		overhead += decimalIntLen(endLine) + 2 // "<n>: "
	case lineRangeCompactNumbered:
		overhead += decimalIntLen(endLine) + 1 // "<n>:"
	}
	if numLines == 1 {
		return min(firstFragLen+overhead, maxLineRangeInitialGrow)
	}
	perLine := max(firstFragLen+overhead, 32)
	if numLines > maxLineRangeInitialGrow/perLine {
		return maxLineRangeInitialGrow
	}
	return numLines * perLine
}

var readRangeReaderPool = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(nil, readRangeBufSize)
	},
}

type quotaContextReader struct {
	r      io.Reader
	ctx    context.Context
	ledger *execLedger
}

func (q *quotaContextReader) Read(p []byte) (int, error) {
	if q.ctx != nil {
		if err := q.ctx.Err(); err != nil {
			return 0, err
		}
	}
	n, err := q.r.Read(p)
	if n > 0 && q.ledger != nil {
		if qErr := q.ledger.recordReadBytes(int64(n)); qErr != nil {
			return 0, qErr
		}
	}
	return n, err
}

// extractLineRangeFromBytes slices 1-indexed lines [startLine, endLine] (or through EOF when !hasEnd)
// directly from data, splitting strictly on '\n' to match strings.Split(string(data), "\n"), and
// formats them according to format.
func extractLineRangeFromBytes(data []byte, ctx context.Context, startLine, endLine int, hasEnd bool, format lineRangeFormat) (string, int, error) {
	if hasEnd && startLine > endLine {
		return "", 0, nil
	}
	pos := 0
	lineNum := 1
	firstLine := 0
	rangeStart := -1
	rangeEnd := 0
	lineCount := 0
	for {
		if ctx != nil && lineNum&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return "", 0, err
			}
		}
		idx := bytes.IndexByte(data[pos:], '\n')
		if idx < 0 {
			if lineNum >= startLine {
				if rangeStart < 0 {
					rangeStart = pos
					firstLine = lineNum
				}
				rangeEnd = len(data)
				lineCount++
			}
			break
		}
		if lineNum >= startLine {
			if rangeStart < 0 {
				rangeStart = pos
				firstLine = lineNum
			}
			rangeEnd = pos + idx
			lineCount++
		}
		if hasEnd && lineNum == endLine {
			break
		}
		pos += idx + 1
		lineNum++
	}
	if lineCount == 0 {
		return "", 0, nil
	}
	sub := data[rangeStart:rangeEnd]
	if format == lineRangePlain {
		return string(sub), lineCount, nil
	}

	prefixBytes := numberedLinePrefixBytes(firstLine, lineCount)
	if format == lineRangeCompactNumbered {
		prefixBytes -= lineCount
	}
	var b strings.Builder
	b.Grow(len(sub) + prefixBytes)
	var prefixBuf [24]byte
	curLine := firstLine
	off := 0
	for {
		if curLine > firstLine {
			b.WriteByte('\n')
		}
		writeLineRangePrefix(&b, &prefixBuf, format, curLine)
		idx := bytes.IndexByte(sub[off:], '\n')
		if idx < 0 {
			b.Write(sub[off:])
			break
		}
		b.Write(sub[off : off+idx])
		off += idx + 1
		curLine++
	}
	return b.String(), lineCount, nil
}

// streamLineRange reads 1-indexed lines [startLine, endLine] (or through EOF when !hasEnd)
// from r using bufio.Reader.ReadSlice('\n'), streaming fragments and optional line prefixes
// directly into a single strings.Builder while charging ledger incrementally per disk read
// and preserving exact strings.Split(text, "\n") semantics including CRLF and trailing newlines.
func streamLineRange(r io.Reader, ctx context.Context, ledger *execLedger, startLine, endLine int, hasEnd bool, format lineRangeFormat) (string, int, error) {
	if hasEnd && startLine > endLine {
		return "", 0, nil
	}
	qr := &quotaContextReader{r: r, ctx: ctx, ledger: ledger}
	br := readRangeReaderPool.Get().(*bufio.Reader)
	br.Reset(qr)
	defer func() {
		br.Reset(nil)
		readRangeReaderPool.Put(br)
	}()

	var b strings.Builder
	var prefixBuf [24]byte
	lineCount := 0
	lineNum := 1
	for {
		if ctx != nil && lineNum&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return "", 0, err
			}
		}

		collecting := lineNum >= startLine
		startedLine := false

		for {
			frag, err := br.ReadSlice('\n')
			if err == bufio.ErrBufferFull {
				if collecting {
					if !startedLine {
						if lineCount == 0 {
							if grow := estimateLineRangeGrow(len(frag), lineNum, endLine, hasEnd, format); grow > 0 {
								b.Grow(grow)
							}
						} else {
							b.WriteByte('\n')
						}
						writeLineRangePrefix(&b, &prefixBuf, format, lineNum)
						startedLine = true
					}
					b.Write(frag)
				}
				continue
			}
			if err != nil && err != io.EOF {
				return "", 0, err
			}

			if err == nil && len(frag) > 0 && frag[len(frag)-1] == '\n' {
				frag = frag[:len(frag)-1]
			}

			if collecting {
				if !startedLine {
					if lineCount == 0 {
						if grow := estimateLineRangeGrow(len(frag), lineNum, endLine, hasEnd, format); grow > 0 {
							b.Grow(grow)
						}
					} else {
						b.WriteByte('\n')
					}
					writeLineRangePrefix(&b, &prefixBuf, format, lineNum)
					startedLine = true
				}
				b.Write(frag)
				lineCount++
			}

			if err == io.EOF {
				return b.String(), lineCount, nil
			}
			if hasEnd && lineNum == endLine {
				return b.String(), lineCount, nil
			}
			lineNum++
			break
		}
	}
}

func (s *sandbox) readFileLineRange(abs string, startLine, endLine int, hasEnd bool, format lineRangeFormat) (string, int, error) {
	if data, ok := s.staged[abs]; ok {
		return extractLineRangeFromBytes(data, s.ctx, startLine, endLine, hasEnd, format)
	}
	var rf safepath.RegularFile
	if err := s.openRegularFileRawInto(abs, &rf); err != nil {
		return "", 0, err
	}
	defer rf.Close()
	if hasEnd && startLine > endLine {
		return "", 0, nil
	}
	return streamLineRange(&rf, s.ctx, s.ledger, startLine, endLine, hasEnd, format)
}

func formatExtractedLineRange(raw []byte, startLine, lineCount int, format lineRangeFormat, truncated bool, maxBytes int64) (string, int) {
	if truncated {
		raw = trimUTF8PrefixBytes(raw, int(maxBytes))
		if len(raw) == 0 {
			return "", 0
		}
		if format == lineRangePlain {
			return string(raw), countLinesBytes(raw)
		}
		estLines := countLinesBytes(raw)
		prefixBytes := numberedLinePrefixBytes(startLine, estLines)
		if format == lineRangeCompactNumbered {
			prefixBytes -= estLines
		}
		var b strings.Builder
		b.Grow(len(raw) + prefixBytes)
		var prefixBuf [24]byte
		curLine := startLine
		outLines := 0
		rem := raw
		for len(rem) > 0 {
			if outLines > 0 {
				b.WriteByte('\n')
			}
			writeLineRangePrefix(&b, &prefixBuf, format, curLine)
			idx := bytes.IndexByte(rem, '\n')
			if idx < 0 {
				b.Write(rem)
				rem = nil
			} else {
				b.Write(rem[:idx])
				rem = rem[idx+1:]
			}
			curLine++
			outLines++
		}
		return b.String(), outLines
	}

	if lineCount == 0 {
		return "", 0
	}
	if format == lineRangePlain {
		return string(raw), lineCount
	}

	prefixBytes := numberedLinePrefixBytes(startLine, lineCount)
	if format == lineRangeCompactNumbered {
		prefixBytes -= lineCount
	}
	var b strings.Builder
	b.Grow(len(raw) + prefixBytes)
	var prefixBuf [24]byte
	curLine := startLine
	off := 0
	for {
		if curLine > startLine {
			b.WriteByte('\n')
		}
		writeLineRangePrefix(&b, &prefixBuf, format, curLine)
		idx := bytes.IndexByte(raw[off:], '\n')
		if idx < 0 {
			b.Write(raw[off:])
			break
		}
		b.Write(raw[off : off+idx])
		off += idx + 1
		curLine++
	}
	return b.String(), lineCount
}

func extractLineRangeFromBytesCapped(data []byte, ctx context.Context, startLine, endLine int, hasEnd bool, format lineRangeFormat, maxBytes int64) (string, int, bool, bool, error) {
	maxBytes = max(maxBytes, 0)
	if hasEnd && startLine > endLine {
		return "", 0, false, false, nil
	}
	sniffEnd := min(len(data), scanStreamSniffBytes)
	if sniffEnd > 0 && bytes.IndexByte(data[:sniffEnd], 0) != -1 {
		return "", 0, false, true, nil
	}

	pos := 0
	lineNum := 1
	firstLine := 0
	rangeStart := -1
	rangeEnd := 0
	lineCount := 0
	truncated := false
	for {
		if ctx != nil && lineNum&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return "", 0, false, false, err
			}
		}
		idx := bytes.IndexByte(data[pos:], '\n')
		if idx < 0 {
			if lineNum >= startLine {
				if rangeStart < 0 {
					rangeStart = pos
					firstLine = lineNum
				}
				if int64(len(data)-rangeStart) > maxBytes {
					truncated = true
					rangeEnd = rangeStart + int(maxBytes) + 1
				} else {
					rangeEnd = len(data)
					lineCount++
				}
			}
			break
		}
		if lineNum >= startLine {
			if rangeStart < 0 {
				rangeStart = pos
				firstLine = lineNum
			}
			lineEnd := pos + idx
			if int64(lineEnd-rangeStart) > maxBytes {
				truncated = true
				rangeEnd = rangeStart + int(maxBytes) + 1
				break
			}
			rangeEnd = lineEnd
			lineCount++
			if hasEnd && lineNum == endLine {
				break
			}
			if int64(lineEnd-rangeStart) == maxBytes {
				truncated = true
				break
			}
		}
		if hasEnd && lineNum == endLine {
			break
		}
		pos += idx + 1
		lineNum++
	}

	if rangeStart < 0 {
		return "", 0, false, false, nil
	}
	sub := data[rangeStart:rangeEnd]
	nulCheckEnd := min(int64(len(sub)), maxBytes)
	if nulCheckEnd > 0 && bytes.IndexByte(sub[:nulCheckEnd], 0) != -1 {
		return "", 0, false, true, nil
	}
	text, outLines := formatExtractedLineRange(sub, firstLine, lineCount, format, truncated, maxBytes)
	return text, outLines, truncated, false, nil
}

func streamLineRangeCapped(r io.Reader, ctx context.Context, ledger *execLedger, startLine, endLine int, hasEnd bool, format lineRangeFormat, maxBytes int64) (string, int, bool, bool, error) {
	text, lineCount, _, truncated, isBinary, err := streamLineRangeCappedInto(r, ctx, ledger, startLine, endLine, hasEnd, format, maxBytes, nil)
	return text, lineCount, truncated, isBinary, err
}

func streamLineRangeCappedInto(r io.Reader, ctx context.Context, ledger *execLedger, startLine, endLine int, hasEnd bool, format lineRangeFormat, maxBytes int64, dst []byte) (string, int, []byte, bool, bool, error) {
	maxBytes = max(maxBytes, 0)
	if hasEnd && startLine > endLine {
		return "", 0, dst, false, false, nil
	}
	qr := &quotaContextReader{r: r, ctx: ctx, ledger: ledger}
	br := readRangeReaderPool.Get().(*bufio.Reader)
	br.Reset(qr)
	defer func() {
		br.Reset(nil)
		readRangeReaderPool.Put(br)
	}()

	sniff, peekErr := br.Peek(scanStreamSniffBytes)
	if len(sniff) > 0 && bytes.IndexByte(sniff, 0) != -1 {
		return "", 0, dst, false, true, nil
	}
	if peekErr != nil && peekErr != io.EOF {
		return "", 0, dst, false, false, peekErr
	}

	raw := dst[:0]
	lineCount := 0
	lineNum := 1
	firstLine := 0
	truncated := false
	for {
		if ctx != nil && lineNum&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return "", 0, raw, false, false, err
			}
		}

		collecting := lineNum >= startLine
		startedLine := false

		for {
			frag, err := br.ReadSlice('\n')
			if err == bufio.ErrBufferFull {
				if collecting {
					if !startedLine {
						if lineCount == 0 {
							firstLine = lineNum
							if grow := estimateLineRangeGrow(len(frag), lineNum, endLine, hasEnd, lineRangePlain); grow > 0 {
								want := int(min(int64(grow), maxBytes+1))
								if cap(raw) < want {
									raw = make([]byte, 0, want)
								}
							}
						} else {
							raw = append(raw, '\n')
						}
						startedLine = true
					}
					if len(frag) > 0 {
						rem := maxBytes - int64(len(raw))
						if int64(len(frag)) > rem {
							if rem > 0 && bytes.IndexByte(frag[:rem], 0) != -1 {
								return "", 0, raw, false, true, nil
							}
							raw = append(raw, frag[:rem+1]...)
							truncated = true
							goto done
						}
						if bytes.IndexByte(frag, 0) != -1 {
							return "", 0, raw, false, true, nil
						}
						raw = append(raw, frag...)
					}
				}
				continue
			}
			if err != nil && err != io.EOF {
				return "", 0, raw, false, false, err
			}

			if err == nil && len(frag) > 0 && frag[len(frag)-1] == '\n' {
				frag = frag[:len(frag)-1]
			}

			if collecting {
				if !startedLine {
					if lineCount == 0 {
						firstLine = lineNum
						if grow := estimateLineRangeGrow(len(frag), lineNum, endLine, hasEnd, lineRangePlain); grow > 0 {
							want := int(min(int64(grow), maxBytes+1))
							if cap(raw) < want {
								raw = make([]byte, 0, want)
							}
						}
					} else {
						raw = append(raw, '\n')
					}
					startedLine = true
				}
				if len(frag) > 0 {
					rem := maxBytes - int64(len(raw))
					if int64(len(frag)) > rem {
						if rem > 0 && bytes.IndexByte(frag[:rem], 0) != -1 {
							return "", 0, raw, false, true, nil
						}
						raw = append(raw, frag[:rem+1]...)
						truncated = true
						goto done
					}
					if bytes.IndexByte(frag, 0) != -1 {
						return "", 0, raw, false, true, nil
					}
					raw = append(raw, frag...)
				}
				lineCount++
			}

			if err == io.EOF {
				goto done
			}
			if hasEnd && lineNum == endLine {
				goto done
			}
			if collecting && int64(len(raw)) >= maxBytes {
				truncated = true
				goto done
			}
			lineNum++
			break
		}
	}

done:
	text, outLines := formatExtractedLineRange(raw, firstLine, lineCount, format, truncated, maxBytes)
	return text, outLines, raw, truncated, false, nil
}

func (s *sandbox) readFileLineRangeCapped(abs string, startLine, endLine int, hasEnd bool, format lineRangeFormat, maxBytes int64) (string, int, int64, bool, bool, error) {
	text, lineCount, _, size, truncated, isBinary, err := s.readFileLineRangeCappedInto(abs, startLine, endLine, hasEnd, format, maxBytes, nil)
	return text, lineCount, size, truncated, isBinary, err
}

func (s *sandbox) readFileLineRangeCappedInto(abs string, startLine, endLine int, hasEnd bool, format lineRangeFormat, maxBytes int64, dst []byte) (string, int, []byte, int64, bool, bool, error) {
	if data, ok := s.staged[abs]; ok {
		text, lineCount, truncated, isBinary, err := extractLineRangeFromBytesCapped(data, s.ctx, startLine, endLine, hasEnd, format, maxBytes)
		return text, lineCount, dst, int64(len(data)), truncated, isBinary, err
	}
	var rf safepath.RegularFile
	if err := s.openRegularFileRawInto(abs, &rf); err != nil {
		return "", 0, dst, 0, false, false, err
	}
	defer rf.Close()
	size := rf.Size()
	if hasEnd && startLine > endLine {
		return "", 0, dst, size, false, false, nil
	}
	text, lineCount, nextDst, truncated, isBinary, err := streamLineRangeCappedInto(&rf, s.ctx, s.ledger, startLine, endLine, hasEnd, format, maxBytes, dst)
	return text, lineCount, nextDst, size, truncated, isBinary, err
}

func readFileRange(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall, sig string, numbered bool) goja.Value {
	pathArg := requireJSTrimmedStringArg(vm, call, 0, sig, "path")
	abs, _, err := sb.resolvePath(pathArg)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	hasStart := false
	hasEnd := false
	startLine := 1
	endLine := 0
	if len(call.Arguments) >= 2 && !isJSNullish(call.Arguments[1]) {
		if optsObj, ok := isJSPlainObject(call.Arguments[1]); ok {
			if len(call.Arguments) >= 3 && !isJSNullish(call.Arguments[2]) {
				panic(vm.NewTypeError(sig + ": cannot pass a third argument when second argument is an options object"))
			}
			o := jsOpts{optsObj}
			o.rejectUnknown(vm, sig, "startLine", "start", "endLine", "end")
			if v, ok := o.optPosIntAlias(vm, sig, "startLine", "start"); ok {
				startLine = v
				hasStart = true
			}
			if v, ok := o.optPosIntAlias(vm, sig, "endLine", "end"); ok {
				endLine = v
				hasEnd = true
			}
		} else {
			startLine = requireJSPosInt(vm, call.Arguments[1], sig, "startLine")
			hasStart = true
			if len(call.Arguments) >= 3 && !isJSNullish(call.Arguments[2]) {
				endLine = requireJSPosInt(vm, call.Arguments[2], sig, "endLine")
				hasEnd = true
			}
		}
	} else if len(call.Arguments) >= 3 && !isJSNullish(call.Arguments[2]) {
		endLine = requireJSPosInt(vm, call.Arguments[2], sig, "endLine")
		hasEnd = true
	}
	if hasEnd && startLine > endLine {
		panic(vm.NewTypeError(fmt.Sprintf("%s: startLine (%d) cannot be greater than endLine (%d)", sig, startLine, endLine)))
	}
	if !numbered && !hasStart && !hasEnd {
		data, err := sb.readFileBytes(abs)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return vm.ToValue(string(data))
	}
	format := lineRangePlain
	if numbered {
		format = lineRangeNumbered
	}
	text, _, err := sb.readFileLineRange(abs, startLine, endLine, hasEnd, format)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	return vm.ToValue(text)
}
