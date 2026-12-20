package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dop251/goja"
)

const (
	maxParallelWorkers = 8
	shellCmdWaitDelay  = 2 * time.Second
)

type checkResult struct {
	OK         bool
	Code       int
	TimedOut   bool
	TotalLines int
	MatchCount int
	Matches    []string
	Tail       []string
	OutputId   string
	Bytes      int
}

func (c checkResult) toMap(durationMs int64, cmdStr string) map[string]any {
	m := map[string]any{
		"ok":         c.OK,
		"code":       c.Code,
		"timedOut":   c.TimedOut,
		"totalLines": c.TotalLines,
		"matchCount": c.MatchCount,
		"matches":    c.Matches,
		"tail":       c.Tail,
		"durationMs": durationMs,
	}
	if c.OutputId != "" {
		m["outputId"] = c.OutputId
		m["bytes"] = c.Bytes
	}
	if cmdStr != "" {
		m["cmd"] = cmdStr
	}
	return m
}

func (c checkResult) failureSummary() string {
	var msg string
	if len(c.Matches) > 0 {
		msg = strings.TrimSpace(c.Matches[0])
	} else if len(c.Tail) > 0 {
		msg = strings.TrimSpace(c.Tail[len(c.Tail)-1])
	}
	if len(msg) > 140 {
		msg = msg[:140] + "..."
	}
	return msg
}

func hasFoldPrefixASCII(s, lowerASCII string) bool {
	if len(s) < len(lowerASCII) {
		return false
	}
	for i := range len(lowerASCII) {
		if (s[i] | 0x20) != lowerASCII[i] {
			return false
		}
	}
	return true
}

// matchDefaultCheckFail is a fast, allocation-free equivalent of
// defaultCheckFailRe.MatchString(line). It scans bytes linearly for the 8
// minimal ASCII tokens (fail, error, err!, err_assertion, exception, panic:,
// fatal:, not ok) and the 3 UTF-8 cross symbols (✗, ✘, ✖), falling back to
// defaultCheckFailRe only when a line contains a non-ASCII byte and no direct
// token matches (preserving Go regexp Unicode case folding).
func matchDefaultCheckFail(line string) bool {
	n := len(line)
	hasNonASCII := false
	for i := range n {
		b := line[i]
		if b >= 0x80 {
			hasNonASCII = true
			if b == 0xe2 && i+2 < n && line[i+1] == 0x9c {
				b2 := line[i+2]
				if b2 == 0x96 || b2 == 0x97 || b2 == 0x98 {
					return true
				}
			}
			continue
		}
		switch b | 0x20 {
		case 'f':
			if i+4 <= n && (line[i+1]|0x20) == 'a' {
				if (line[i+2]|0x20) == 'i' && (line[i+3]|0x20) == 'l' {
					return true
				}
				if i+6 <= n && (line[i+2]|0x20) == 't' && (line[i+3]|0x20) == 'a' && (line[i+4]|0x20) == 'l' && line[i+5] == ':' {
					return true
				}
			}
		case 'e':
			if i+4 <= n {
				b1 := line[i+1] | 0x20
				if b1 == 'r' && (line[i+2]|0x20) == 'r' {
					b3 := line[i+3]
					if b3 == '!' {
						return true
					}
					if i+5 <= n && (b3|0x20) == 'o' && (line[i+4]|0x20) == 'r' {
						return true
					}
					if i+13 <= n && b3 == '_' && hasFoldPrefixASCII(line[i+4:], "assertion") {
						return true
					}
				} else if b1 == 'x' && i+9 <= n && hasFoldPrefixASCII(line[i+2:], "ception") {
					return true
				}
			}
		case 'p':
			if i+6 <= n &&
				(line[i+1]|0x20) == 'a' &&
				(line[i+2]|0x20) == 'n' &&
				(line[i+3]|0x20) == 'i' &&
				(line[i+4]|0x20) == 'c' &&
				line[i+5] == ':' {
				return true
			}
		case 'n':
			if i+6 <= n &&
				(line[i+1]|0x20) == 'o' &&
				(line[i+2]|0x20) == 't' &&
				line[i+3] == ' ' &&
				(line[i+4]|0x20) == 'o' &&
				(line[i+5]|0x20) == 'k' {
				return true
			}
		}
	}
	if hasNonASCII {
		return defaultCheckFailRe.MatchString(line)
	}
	return false
}

func isBlankLine(s string) bool {
	for i := range len(s) {
		b := s[i]
		if b >= 0x80 {
			return strings.TrimSpace(s[i:]) == ""
		}
		if b != ' ' && b != '\t' && b != '\r' && b != '\n' && b != '\v' && b != '\f' {
			return false
		}
	}
	return true
}

func distillCheckOutput(code int, stdout, stderr string, timedOut bool, filterRe *regexp.Regexp, maxMatches, tailLines, contextLines int) checkResult {
	return distillCheckOutputScoped("", "", code, stdout, stderr, timedOut, filterRe, maxMatches, tailLines, contextLines)
}

func distillCheckOutputScoped(sessionID, canonicalRoot string, code int, stdout, stderr string, timedOut bool, filterRe *regexp.Regexp, maxMatches, tailLines, contextLines int) checkResult {
	combined := stdout
	if stderr != "" {
		if combined != "" && !strings.HasSuffix(combined, "\n") {
			combined += "\n"
		}
		combined += stderr
	}
	trimmed := strings.TrimRight(combined, "\n")
	useFastDefault := filterRe == defaultCheckFailRe
	matches := []string{}
	matchCount := 0
	totalLines := 0
	pendingContext := 0
	var tailRing []string
	tailCount := 0

	if trimmed != "" {
		for rest := trimmed; ; {
			nl := strings.IndexByte(rest, '\n')
			var l string
			if nl >= 0 {
				l = rest[:nl]
				rest = rest[nl+1:]
			} else {
				l = rest
			}
			totalLines++

			blank := isBlankLine(l)
			if !blank && tailLines > 0 {
				if tailRing == nil {
					tailRing = make([]string, tailLines)
				}
				tailRing[tailCount%tailLines] = l
				tailCount++
			}

			var matched bool
			if useFastDefault {
				matched = matchDefaultCheckFail(l)
			} else {
				matched = filterRe.MatchString(l)
			}

			if matched {
				matchCount++
				if !blank && pendingContext > 0 {
					pendingContext--
				}
				if len(matches) < maxMatches {
					matches = append(matches, l)
					if contextLines > 0 {
						pendingContext += contextLines
					}
				}
			} else if !blank && pendingContext > 0 {
				pendingContext--
				if len(matches) < maxMatches {
					matches = append(matches, l)
				}
			}

			if nl < 0 {
				break
			}
		}
	}

	var tail []string
	if tailCount > 0 {
		if tailCount <= tailLines {
			tail = tailRing[:tailCount]
		} else {
			if start := tailCount % tailLines; start != 0 {
				slices.Reverse(tailRing[:start])
				slices.Reverse(tailRing[start:])
				slices.Reverse(tailRing)
			}
			tail = tailRing
		}
	}

	ok := code == 0 && !timedOut
	outId := ""
	if len(combined) > 0 && (!ok || len(combined) > 2048) {
		toCache := combined
		if len(toCache) > maxCacheBytes {
			toCache = trimUTF8Prefix(toCache, maxCacheBytes)
		}
		outId = globalOutputCache.put(toCache, sessionID, canonicalRoot)
	}
	return checkResult{
		OK:         ok,
		Code:       code,
		TimedOut:   timedOut,
		TotalLines: totalLines,
		MatchCount: matchCount,
		Matches:    matches,
		Tail:       tail,
		OutputId:   outId,
		Bytes:      len(combined),
	}
}

func shQuoteString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func shQuoteJSValue(vm *goja.Runtime, ctx context.Context, v goja.Value) string {
	totalElems := 0
	return shQuoteJSValueBounded(vm, ctx, v, 0, nil, &totalElems)
}

func shQuoteJSValueBounded(vm *goja.Runtime, ctx context.Context, v goja.Value, depth int, visited map[*goja.Object]bool, totalElems *int) string {
	if v == nil || goja.IsUndefined(v) {
		return "''"
	}
	if goja.IsNull(v) {
		return "''"
	}
	if obj, ok := v.(*goja.Object); ok {
		if obj.ClassName() == "Array" {
			if visited != nil && visited[obj] {
				panic(vm.NewTypeError("sh.quote: cyclic array reference detected"))
			}
			if depth >= maxSHQuoteDepth {
				panic(vm.NewTypeError(fmt.Sprintf("sh.quote: array nesting depth exceeds maximum of %d", maxSHQuoteDepth)))
			}
			n := jsArrayLength(vm, obj, maxJSArrayLen, "sh.quote")
			if visited == nil {
				visited = make(map[*goja.Object]bool, 4)
			}
			visited[obj] = true
			defer delete(visited, obj)

			parts := make([]string, 0, boundedSliceCap(n))
			for i := range n {
				*totalElems++
				if *totalElems > maxJSArrayLen {
					panic(vm.NewTypeError(fmt.Sprintf("sh.quote: total array elements exceed maximum of %d", maxJSArrayLen)))
				}
				checkJSLoopCtx(vm, ctx, *totalElems)
				elem := obj.Get(strconv.Itoa(i))
				parts = append(parts, shQuoteJSValueBounded(vm, ctx, elem, depth+1, visited, totalElems))
			}
			return strings.Join(parts, " ")
		}
		if rawVal := obj.Get("raw"); rawVal != nil && !goja.IsUndefined(rawVal) && !goja.IsNull(rawVal) {
			return rawVal.String()
		}
	}
	return shQuoteString(v.String())
}

func buildShellTemplateCommand(vm *goja.Runtime, ctx context.Context, call goja.FunctionCall) string {
	if len(call.Arguments) == 0 {
		panic(vm.NewTypeError("sh.$(command) or sh.$`...` requires a command"))
	}
	arg0 := call.Arguments[0]
	if arr, ok := arg0.(*goja.Object); ok && arr.ClassName() == "Array" {
		n := jsArrayLength(vm, arr, maxJSArrayLen, "sh.$")
		var b strings.Builder
		for i := range n {
			checkJSLoopCtx(vm, ctx, i)
			if part := arr.Get(strconv.Itoa(i)); part != nil && !goja.IsUndefined(part) && !goja.IsNull(part) {
				b.WriteString(part.String())
			}
			if i+1 < len(call.Arguments) {
				b.WriteString(shQuoteJSValue(vm, ctx, call.Arguments[i+1]))
			}
		}
		return b.String()
	}
	return arg0.String()
}

func combineStdoutStderr(stdout, stderr string) string {
	if stderr == "" {
		return stdout
	}
	if stdout == "" {
		return "[stderr]\n" + stderr
	}
	if !strings.HasSuffix(stdout, "\n") {
		return stdout + "\n[stderr]\n" + stderr
	}
	return stdout + "[stderr]\n" + stderr
}

func makeShellResultObject(vm *goja.Runtime, code int, stdout, stderr string, timedOut bool, durationMs int64) goja.Value {
	combined := combineStdoutStderr(stdout, stderr)
	obj := vm.NewObject()
	_ = obj.Set("ok", code == 0 && !timedOut)
	_ = obj.Set("code", code)
	_ = obj.Set("stdout", stdout)
	_ = obj.Set("stderr", stderr)
	_ = obj.Set("timedOut", timedOut)
	_ = obj.Set("durationMs", durationMs)
	_ = obj.Set("output", combined)

	// Attach helper methods on the prototype so Export() / json.Marshal sees only clean data fields.
	proto := vm.NewObject()
	_ = proto.Set("text", func(call goja.FunctionCall) goja.Value {
		if thisObj, ok := call.This.(*goja.Object); ok {
			if sv := thisObj.Get("stdout"); sv != nil && !goja.IsUndefined(sv) {
				return sv
			}
		}
		return vm.ToValue(stdout)
	})
	_ = proto.Set("lines", func(call goja.FunctionCall) goja.Value {
		s := stdout
		if thisObj, ok := call.This.(*goja.Object); ok {
			if sv := thisObj.Get("stdout"); sv != nil && !goja.IsUndefined(sv) {
				s = sv.String()
			}
		}
		trimmed := strings.TrimRight(s, "\r\n")
		if trimmed == "" {
			return vm.ToValue([]string{})
		}
		return vm.ToValue(strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n"))
	})
	_ = proto.Set("json", func(call goja.FunctionCall) goja.Value {
		s := stdout
		if thisObj, ok := call.This.(*goja.Object); ok {
			if sv := thisObj.Get("stdout"); sv != nil && !goja.IsUndefined(sv) {
				s = sv.String()
			}
		}
		var parsed any
		if err := json.Unmarshal([]byte(s), &parsed); err != nil {
			panic(vm.NewGoError(fmt.Errorf("shell result .json() parse error: %w", err)))
		}
		return vm.ToValue(parsed)
	})
	_ = obj.SetPrototype(proto)
	return obj
}

func runShellCmdRaw(ctx context.Context, cwd, cmdStr, stdinStr string) (code int, stdout, stderr string, timedOut bool) {
	cmd := exec.CommandContext(ctx, "sh", "-c", cmdStr)
	cmd.Dir = cwd
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			if killErr := cmd.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) && !errors.Is(killErr, syscall.ESRCH) {
				return killErr
			}
		}
		return nil
	}
	cmd.WaitDelay = shellCmdWaitDelay
	if stdinStr != "" {
		cmd.Stdin = strings.NewReader(stdinStr)
	}
	outBuf := &cappedSyncBuffer{maxSize: maxJobOutputBytes}
	errBuf := &cappedSyncBuffer{maxSize: maxJobOutputBytes}
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf
	runErr := cmd.Run()
	code = 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = -1
		}
	}
	return code, outBuf.String(), errBuf.String(), errors.Is(ctx.Err(), context.DeadlineExceeded)
}

type parallelCmdResult struct {
	cmd        string
	code       int
	stdout     string
	stderr     string
	timedOut   bool
	durationMs int64
}

func runParallelCommands(ctx context.Context, cwd string, cmds []string, stdinStr string) []parallelCmdResult {
	results := make([]parallelCmdResult, len(cmds))
	workers := min(len(cmds), maxParallelWorkers)
	if workers < 1 {
		return results
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, cmdStr := range cmds {
		wg.Add(1)
		go func(idx int, c string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			t0 := time.Now()
			code, out, errOut, timedOut := runShellCmdRaw(ctx, cwd, c, stdinStr)
			results[idx] = parallelCmdResult{
				cmd:        c,
				code:       code,
				stdout:     out,
				stderr:     errOut,
				timedOut:   timedOut,
				durationMs: time.Since(t0).Milliseconds(),
			}
		}(i, cmdStr)
	}
	wg.Wait()
	return results
}
