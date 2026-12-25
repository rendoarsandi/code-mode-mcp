package main

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"strings"
	"sync"

	"github.com/dop251/goja"
)

const readRangeBufSize = 32 * 1024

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
// directly from data, splitting strictly on '\n' to match strings.Split(string(data), "\n").
func extractLineRangeFromBytes(data []byte, ctx context.Context, startLine, endLine int, hasEnd bool) ([]string, error) {
	if hasEnd && startLine > endLine {
		return nil, nil
	}
	var lines []string
	if hasEnd {
		lines = make([]string, 0, min(endLine-startLine+1, 256))
	}
	pos := 0
	lineNum := 1
	for {
		if ctx != nil && lineNum&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		idx := bytes.IndexByte(data[pos:], '\n')
		if idx < 0 {
			if lineNum >= startLine {
				lines = append(lines, string(data[pos:]))
			}
			return lines, nil
		}
		if lineNum >= startLine {
			lines = append(lines, string(data[pos:pos+idx]))
		}
		if hasEnd && lineNum == endLine {
			return lines, nil
		}
		pos += idx + 1
		lineNum++
	}
}

// streamLineRange reads 1-indexed lines [startLine, endLine] (or through EOF when !hasEnd)
// from r using bufio.Reader.ReadSlice('\n'), charging ledger incrementally per disk read and
// preserving exact strings.Split(text, "\n") semantics including CRLF and trailing newlines.
func streamLineRange(r io.Reader, ctx context.Context, ledger *execLedger, startLine, endLine int, hasEnd bool) ([]string, error) {
	if hasEnd && startLine > endLine {
		return nil, nil
	}
	qr := &quotaContextReader{r: r, ctx: ctx, ledger: ledger}
	br := readRangeReaderPool.Get().(*bufio.Reader)
	br.Reset(qr)
	defer func() {
		br.Reset(nil)
		readRangeReaderPool.Put(br)
	}()

	var lines []string
	if hasEnd && endLine >= startLine {
		lines = make([]string, 0, min(endLine-startLine+1, 256))
	}

	var lineBuf []byte
	lineNum := 1
	for {
		if ctx != nil && lineNum&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}

		collecting := lineNum >= startLine
		lineBuf = lineBuf[:0]
		multiChunk := false

		for {
			frag, err := br.ReadSlice('\n')
			if err == bufio.ErrBufferFull {
				if collecting {
					lineBuf = append(lineBuf, frag...)
					multiChunk = true
				}
				continue
			}
			if err != nil && err != io.EOF {
				return nil, err
			}

			if err == nil && len(frag) > 0 && frag[len(frag)-1] == '\n' {
				frag = frag[:len(frag)-1]
			}

			if collecting {
				if multiChunk {
					lineBuf = append(lineBuf, frag...)
					lines = append(lines, string(lineBuf))
				} else {
					lines = append(lines, string(frag))
				}
			}

			if err == io.EOF {
				return lines, nil
			}
			if hasEnd && lineNum == endLine {
				return lines, nil
			}
			lineNum++
			break
		}
	}
}

func (s *sandbox) readFileLineRange(abs string, startLine, endLine int, hasEnd bool) ([]string, error) {
	if data, ok := s.staged[abs]; ok {
		return extractLineRangeFromBytes(data, s.ctx, startLine, endLine, hasEnd)
	}
	f, _, err := s.openRegularFileReadOnly(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if hasEnd && startLine > endLine {
		return nil, nil
	}
	return streamLineRange(f, s.ctx, s.ledger, startLine, endLine, hasEnd)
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
			if v, ok := o.optIntStrict(vm, "startLine", sig); ok {
				startLine = v
				hasStart = true
			} else if v, ok := o.optIntStrict(vm, "start", sig); ok {
				startLine = v
				hasStart = true
			}
			if v, ok := o.optIntStrict(vm, "endLine", sig); ok {
				endLine = v
				hasEnd = true
			} else if v, ok := o.optIntStrict(vm, "end", sig); ok {
				endLine = v
				hasEnd = true
			}
		} else {
			startLine = requireJSInt(vm, call.Arguments[1], sig, "startLine")
			hasStart = true
			if len(call.Arguments) >= 3 && !isJSNullish(call.Arguments[2]) {
				endLine = requireJSInt(vm, call.Arguments[2], sig, "endLine")
				hasEnd = true
			}
		}
	} else if len(call.Arguments) >= 3 && !isJSNullish(call.Arguments[2]) {
		endLine = requireJSInt(vm, call.Arguments[2], sig, "endLine")
		hasEnd = true
	}
	if !numbered && !hasStart && !hasEnd {
		data, err := sb.readFileBytes(abs)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return vm.ToValue(string(data))
	}
	startLine = max(startLine, 1)
	lines, err := sb.readFileLineRange(abs, startLine, endLine, hasEnd)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if len(lines) == 0 {
		return vm.ToValue("")
	}
	if numbered {
		return vm.ToValue(formatNumberedLines(lines, startLine))
	}
	return vm.ToValue(strings.Join(lines, "\n"))
}
