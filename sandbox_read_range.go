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
