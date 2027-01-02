package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dop251/goja"
)

const (
	maxShellCallsPerExec    = 40
	maxNetCallsPerExec      = 40
	maxTmpFilesPerExec      = 256
	maxReadBytesPerExec     = 64 << 20 // 64 MiB per invocation
	maxWriteBytesPerExec    = 64 << 20 // 64 MiB per invocation
	maxStatScanBytesPerExec = 64 << 20 // 64 MiB per invocation for fs.stat line counting
	maxConcurrentJobs       = 8
	maxRetainedJobs      = 32
	maxJobOutputBytes    = 2 << 20  // 2 MiB per job stream
	maxSHQuoteBytes      = 4 << 20  // 4 MiB max quoted output for sh.quote / sh.$
	maxCheckTailLines    = 10000
	maxCheckMatches      = 10000
	maxCheckContextLines = 1000
	maxGitStderrBytes    = 64 << 10 // 64 KiB for git stderr messages
	maxParallelWorkers   = 8
	jobTailMaxLines       = 8
	jobTailMaxBytes       = 300
	shellCmdWaitDelay     = 2 * time.Second
	defaultJobMaxLifetime = 30 * time.Minute
	jobKillWaitTimeout    = shellCmdWaitDelay + 500*time.Millisecond
)

type failedCheckEntry struct {
	Command  string
	Code     int
	TimedOut bool
	Summary  string
	OutputId string
}

// execLedger tracks per-invocation shell/net/read/write quotas, completed mutating/shell steps, and any failed sh.check / sh.checkAll checks.
type execLedger struct {
	mu             sync.Mutex
	shellCalls     int
	netCalls       int
	tmpFiles       int
	fileReadBytes  int64
	fileWriteBytes int64
	statScanBytes  int64
	failedChecks   []failedCheckEntry
	completedSteps []string
}

func newExecLedger() *execLedger {
	return &execLedger{}
}

func (l *execLedger) checkShellQuota(n int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.shellCalls+n > maxShellCallsPerExec {
		return fmt.Errorf("shell call quota exceeded (%d + %d > %d max per invocation)", l.shellCalls, n, maxShellCallsPerExec)
	}
	l.shellCalls += n
	return nil
}

func (l *execLedger) checkNetQuota(n int) error {
	if n <= 0 {
		return nil
	}
	if l == nil {
		if n > maxNetCallsPerExec {
			return fmt.Errorf("net call quota exceeded (0 + %d > %d max per invocation)", n, maxNetCallsPerExec)
		}
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if n > maxNetCallsPerExec-l.netCalls {
		return fmt.Errorf("net call quota exceeded (%d + %d > %d max per invocation)", l.netCalls, n, maxNetCallsPerExec)
	}
	l.netCalls += n
	return nil
}

var errTmpFileQuotaExceeded = errors.New("temp file count quota exceeded")

func (l *execLedger) checkTmpFileQuota(n int) error {
	if n <= 0 {
		return nil
	}
	if l == nil {
		if n > maxTmpFilesPerExec {
			return fmt.Errorf("%w (0 + %d > %d max per invocation)", errTmpFileQuotaExceeded, n, maxTmpFilesPerExec)
		}
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if n > maxTmpFilesPerExec-l.tmpFiles {
		return fmt.Errorf("%w (%d + %d > %d max per invocation)", errTmpFileQuotaExceeded, l.tmpFiles, n, maxTmpFilesPerExec)
	}
	l.tmpFiles += n
	return nil
}

var errReadQuotaExceeded = errors.New("file read byte quota exceeded")

func readQuotaExceededError() error {
	return fmt.Errorf("%w (%d MiB max per invocation)", errReadQuotaExceeded, maxReadBytesPerExec/(1024*1024))
}

func (l *execLedger) remainingByteQuota(field func(*execLedger) *int64, limit int64) int64 {
	if l == nil {
		return limit
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	rem := limit - *field(l)
	if rem < 0 {
		return 0
	}
	return rem
}

func (l *execLedger) recordByteQuota(field func(*execLedger) *int64, n, limit int64, exceededErr func() error) error {
	if n <= 0 {
		return nil
	}
	if l == nil {
		if n > limit {
			return exceededErr()
		}
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	used := field(l)
	*used += n
	if *used > limit {
		return exceededErr()
	}
	return nil
}

func (l *execLedger) remainingReadBytes() int64 {
	return l.remainingByteQuota(func(l *execLedger) *int64 { return &l.fileReadBytes }, maxReadBytesPerExec)
}

func (l *execLedger) recordReadBytes(n int64) error {
	return l.recordByteQuota(func(l *execLedger) *int64 { return &l.fileReadBytes }, n, maxReadBytesPerExec, readQuotaExceededError)
}

var errWriteQuotaExceeded = errors.New("file write byte quota exceeded")

func writeQuotaExceededError() error {
	return fmt.Errorf("%w (%d MiB max per invocation)", errWriteQuotaExceeded, maxWriteBytesPerExec/(1024*1024))
}

func (l *execLedger) remainingWriteBytes() int64 {
	return l.remainingByteQuota(func(l *execLedger) *int64 { return &l.fileWriteBytes }, maxWriteBytesPerExec)
}

func (l *execLedger) recordWriteBytes(n int64) error {
	return l.recordByteQuota(func(l *execLedger) *int64 { return &l.fileWriteBytes }, n, maxWriteBytesPerExec, writeQuotaExceededError)
}

var errStatScanQuotaExceeded = errors.New("stat line-scan byte quota exceeded")

func (l *execLedger) remainingStatScanBytes() int64 {
	return l.remainingByteQuota(func(l *execLedger) *int64 { return &l.statScanBytes }, maxStatScanBytesPerExec)
}

func (l *execLedger) recordStatScanBytes(n int64) error {
	return l.recordByteQuota(func(l *execLedger) *int64 { return &l.statScanBytes }, n, maxStatScanBytesPerExec, func() error { return errStatScanQuotaExceeded })
}

func (l *execLedger) recordStep(step string) {
	if l == nil || step == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.completedSteps = append(l.completedSteps, step)
}

func (l *execLedger) snapshotSteps() []string {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.completedSteps) == 0 {
		return nil
	}
	return slices.Clone(l.completedSteps)
}

func shortStepArg(s string, maxLen int) string {
	clean := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", " "), "\n", " "))
	r := []rune(clean)
	if len(r) > maxLen {
		return string(r[:maxLen]) + "..."
	}
	return clean
}

func (l *execLedger) recordFailedCheck(cmd string, code int, timedOut bool, summary, outputId string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failedChecks = append(l.failedChecks, failedCheckEntry{
		Command:  cmd,
		Code:     code,
		TimedOut: timedOut,
		Summary:  summary,
		OutputId: outputId,
	})
}

func (l *execLedger) formatFailedChecks() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.failedChecks) == 0 {
		return nil
	}
	out := make([]string, 0, len(l.failedChecks))
	seen := make(map[string]bool, len(l.failedChecks))
	for _, fc := range l.failedChecks {
		cmdShort := strings.TrimSpace(strings.ReplaceAll(fc.Command, "\n", " "))
		if len(cmdShort) > 80 {
			cmdShort = cmdShort[:80] + "..."
		}
		var status string
		if fc.TimedOut {
			status = "timed out"
		} else {
			status = fmt.Sprintf("exit %d", fc.Code)
		}
		if fc.OutputId != "" {
			status += ", outputId=" + fc.OutputId
		}
		line := fmt.Sprintf("`%s` (%s)", cmdShort, status)
		if fc.Summary != "" {
			line += ": " + fc.Summary
		}
		if !seen[line] {
			seen[line] = true
			out = append(out, line)
		}
	}
	return out
}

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

func attachLazyShellOutputAccessors(vm *goja.Runtime, obj *goja.Object, stdout, stderr string) {
	var combined string
	var computed bool
	outputGetter := vm.ToValue(func(goja.FunctionCall) goja.Value {
		if !computed {
			combined = combineStdoutStderr(stdout, stderr)
			computed = true
		}
		return vm.ToValue(combined)
	})
	_ = obj.DefineAccessorProperty("output", outputGetter, nil, goja.FLAG_FALSE, goja.FLAG_FALSE)
	_ = obj.DefineAccessorProperty("out", outputGetter, nil, goja.FLAG_FALSE, goja.FLAG_FALSE)
}

func attachNonEnumerableShellStreams(vm *goja.Runtime, obj *goja.Object, stdout, stderr string) {
	_ = obj.DefineDataProperty("stdout", vm.ToValue(stdout), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	_ = obj.DefineDataProperty("stderr", vm.ToValue(stderr), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	attachLazyShellOutputAccessors(vm, obj, stdout, stderr)
}

func makeCheckResultObject(vm *goja.Runtime, c checkResult, durationMs int64, cmdStr, stdout, stderr string) *goja.Object {
	obj := vm.NewObject()
	_ = obj.Set("ok", c.OK)
	_ = obj.Set("code", c.Code)
	_ = obj.Set("timedOut", c.TimedOut)
	_ = obj.Set("totalLines", c.TotalLines)
	_ = obj.Set("matchCount", c.MatchCount)
	_ = obj.Set("matches", toJSValue(vm, c.Matches))
	_ = obj.Set("tail", toJSValue(vm, c.Tail))
	_ = obj.Set("durationMs", durationMs)
	if c.OutputId != "" {
		_ = obj.Set("outputId", c.OutputId)
		_ = obj.Set("bytes", c.Bytes)
	}
	if cmdStr != "" {
		_ = obj.Set("cmd", cmdStr)
	}
	attachNonEnumerableShellStreams(vm, obj, stdout, stderr)
	return obj
}

func makeDetachedCheckResultObject(vm *goja.Runtime, jobID int, durationMs int64, stdout, stderr string) *goja.Object {
	obj := vm.NewObject()
	_ = obj.Set("ok", false)
	_ = obj.Set("detached", true)
	_ = obj.Set("running", true)
	_ = obj.Set("jobId", jobID)
	_ = obj.Set("code", 0)
	_ = obj.Set("timedOut", false)
	_ = obj.Set("totalLines", 0)
	_ = obj.Set("matchCount", 0)
	_ = obj.Set("matches", vm.NewArray())
	_ = obj.Set("tail", vm.NewArray())
	_ = obj.Set("durationMs", durationMs)
	attachNonEnumerableShellStreams(vm, obj, stdout, stderr)
	return obj
}

func failureSummaryAnchorTier(trimmed string) int {
	if trimmed == "" {
		return 0
	}
	// Tier 2 (highest): specific test-case or explicit failure banner.
	if strings.HasPrefix(trimmed, "--- FAIL:") ||
		strings.HasPrefix(trimmed, "FAIL:") ||
		strings.HasPrefix(trimmed, "not ok ") ||
		strings.HasPrefix(trimmed, "FAILED ") ||
		strings.HasSuffix(trimmed, " ... FAILED") ||
		strings.HasPrefix(trimmed, "✗ ") ||
		strings.HasPrefix(trimmed, "✘ ") ||
		strings.HasPrefix(trimmed, "✖ ") ||
		strings.HasPrefix(trimmed, "× ") {
		return 2
	}
	// Tier 1: package/file-level failure line (e.g. "FAIL\tpkg/foo" or "FAIL src/a.test.ts"),
	// excluding bare "FAIL".
	if (strings.HasPrefix(trimmed, "FAIL\t") || strings.HasPrefix(trimmed, "FAIL ")) && len(trimmed) > 5 {
		return 1
	}
	return 0
}

const (
	maxFailureSummaryBytes       = 420
	maxFailureSummaryDetailLines = 3
)

func isFailureSummaryStopLine(raw, trimmed string) bool {
	if trimmed == "FAIL" ||
		trimmed == "PASS" ||
		strings.HasPrefix(trimmed, "FAIL\t") ||
		strings.HasPrefix(trimmed, "FAIL ") ||
		strings.HasPrefix(trimmed, "ok\t") {
		return true
	}
	// Stop at a subsequent unindented top-level Go test failure banner, while
	// still keeping indented subtest headers ("    --- FAIL: TestOuter/sub").
	if strings.HasPrefix(trimmed, "--- FAIL: ") && !strings.HasPrefix(raw, " ") && !strings.HasPrefix(raw, "\t") {
		return true
	}
	return false
}

func appendFailureSummaryDetails(anchor string, list []string, idx int) string {
	var b strings.Builder
	b.WriteString(anchor)
	added := 0
	for i := idx + 1; i < len(list) && added < maxFailureSummaryDetailLines; i++ {
		raw := list[i]
		next := strings.TrimSpace(raw)
		if next == "" {
			continue
		}
		if next == "FAIL" && strings.Contains(anchor, "[build failed]") {
			continue
		}
		if isFailureSummaryStopLine(raw, next) {
			break
		}
		if b.Len()+3+len(next) > maxFailureSummaryBytes {
			rem := maxFailureSummaryBytes - b.Len() - 6 // " | " + "..."
			if rem > 16 {
				b.WriteString(" | ")
				b.WriteString(trimUTF8Prefix(next, rem))
				b.WriteString("...")
			}
			break
		}
		b.WriteString(" | ")
		b.WriteString(next)
		added++
	}
	return b.String()
}

func (c checkResult) failureSummary() string {
	var msg string
	bestTier := 0
	var bestList []string
	bestIdx := -1
	for _, list := range [][]string{c.Matches, c.Tail} {
		for i, raw := range list {
			trimmed := strings.TrimSpace(raw)
			if tier := failureSummaryAnchorTier(trimmed); tier > bestTier {
				bestTier = tier
				msg = trimmed
				bestList = list
				bestIdx = i
				if bestTier == 2 {
					break
				}
			}
		}
		if bestTier == 2 {
			break
		}
	}
	if msg == "" {
		if len(c.Matches) > 0 {
			msg = strings.TrimSpace(c.Matches[0])
			bestList = c.Matches
			bestIdx = 0
		} else if len(c.Tail) > 0 {
			msg = strings.TrimSpace(c.Tail[len(c.Tail)-1])
			bestList = c.Tail
			bestIdx = len(c.Tail) - 1
		}
	}
	if msg == "" {
		return ""
	}
	if len(msg) > maxFailureSummaryBytes {
		return trimUTF8Prefix(msg, maxFailureSummaryBytes-3) + "..."
	}
	// Prefer c.Tail as the source of follow-up detail lines because c.Matches
	// omits non-matching assertion lines when contextLines == 0.
	for i, raw := range c.Tail {
		if strings.TrimSpace(raw) == msg {
			return appendFailureSummaryDetails(msg, c.Tail, i)
		}
	}
	if bestIdx >= 0 && len(bestList) > bestIdx {
		return appendFailureSummaryDetails(msg, bestList, bestIdx)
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
				if tailCount < tailLines {
					if tailRing == nil {
						tailRing = make([]string, 0, min(tailLines, 64))
					}
					tailRing = append(tailRing, l)
				} else {
					tailRing[tailCount%tailLines] = l
				}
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
			tail = tailRing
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
		outId = globalOutputCache.put(combined, sessionID, canonicalRoot)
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

func shQuoteCheckBudget(vm *goja.Runtime, b *strings.Builder, add, maxBytes int, label string) {
	if add < 0 || add > maxBytes || b.Len() > maxBytes-add {
		throwRangeError(vm, vm.Get("RangeError"), fmt.Sprintf("%s: output exceeds maximum size of %d bytes", label, maxBytes))
	}
}

func shQuoteStringInto(vm *goja.Runtime, b *strings.Builder, s string, maxBytes int, label string) {
	// Fast pre-check before touching the builder: even with zero single quotes,
	// quoting s requires len(s)+2 bytes.
	shQuoteCheckBudget(vm, b, len(s)+2, maxBytes, label)
	b.WriteByte('\'')
	rest := s
	for {
		idx := strings.IndexByte(rest, '\'')
		if idx < 0 {
			shQuoteCheckBudget(vm, b, len(rest)+1, maxBytes, label)
			b.WriteString(rest)
			b.WriteByte('\'')
			return
		}
		// Replacing '\'' adds 3 extra bytes ("'\\''" = 4 bytes) plus the prefix and closing quote.
		shQuoteCheckBudget(vm, b, idx+4+len(rest)-idx, maxBytes, label)
		b.WriteString(rest[:idx])
		b.WriteString("'\\''")
		rest = rest[idx+1:]
	}
}

func shQuoteJSValue(vm *goja.Runtime, ctx context.Context, v goja.Value) string {
	var b strings.Builder
	totalElems := 0
	shQuoteJSValueInto(vm, ctx, &b, v, 0, nil, &totalElems, maxSHQuoteBytes, "sh.quote")
	return b.String()
}

func isJSShellTemplateArray(v goja.Value) (*goja.Object, bool) {
	arr, ok := isJSArray(v)
	if !ok {
		return nil, false
	}
	if _, hasRaw := isJSArray(arr.Get("raw")); !hasRaw {
		return nil, false
	}
	if !slices.Contains(arr.GetOwnPropertyNames(), "raw") {
		return nil, false
	}
	return arr, true
}

func shQuoteJSValueInto(vm *goja.Runtime, ctx context.Context, b *strings.Builder, v goja.Value, depth int, visited map[*goja.Object]bool, totalElems *int, maxBytes int, label string) {
	const sig = "sh.quote(value)"
	if isJSNullish(v) {
		shQuoteCheckBudget(vm, b, 2, maxBytes, label)
		b.WriteString("''")
		return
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

			for i := range n {
				*totalElems++
				if *totalElems > maxJSArrayLen {
					panic(vm.NewTypeError(fmt.Sprintf("sh.quote: total array elements exceed maximum of %d", maxJSArrayLen)))
				}
				checkJSLoopCtx(vm, ctx, *totalElems)
				if i > 0 {
					shQuoteCheckBudget(vm, b, 1, maxBytes, label)
					b.WriteByte(' ')
				}
				elem := obj.Get(strconv.Itoa(i))
				shQuoteJSValueInto(vm, ctx, b, elem, depth+1, visited, totalElems, maxBytes, label)
			}
			return
		}
		if plainObj, isPlain := isJSPlainObject(v); isPlain {
			if rawVal := plainObj.Get("raw"); !isJSNullish(rawVal) {
				raw := requireJSStringVal(vm, rawVal, sig, "raw")
				shQuoteCheckBudget(vm, b, len(raw), maxBytes, label)
				b.WriteString(raw)
				return
			}
		}
		shQuoteStringInto(vm, b, requireJSStringVal(vm, v, sig, "value"), maxBytes, label)
		return
	}
	shQuoteStringInto(vm, b, v.String(), maxBytes, label)
}

func buildShellTemplateCommand(vm *goja.Runtime, ctx context.Context, call goja.FunctionCall) string {
	const sig = "sh.$(command) or sh.$`...`"
	if len(call.Arguments) == 0 {
		panic(vm.NewTypeError(sig + " requires a command"))
	}
	arg0 := call.Arguments[0]
	if arr, ok := isJSShellTemplateArray(arg0); ok {
		n := jsArrayLength(vm, arr, maxJSArrayLen, "sh.$")
		var b strings.Builder
		totalElems := 0
		for i := range n {
			checkJSLoopCtx(vm, ctx, i)
			if part := arr.Get(strconv.Itoa(i)); !isJSNullish(part) {
				s := requireJSStringVal(vm, part, sig, "template part")
				shQuoteCheckBudget(vm, &b, len(s), maxSHQuoteBytes, "sh.$")
				b.WriteString(s)
			}
			if i+1 < len(call.Arguments) {
				shQuoteJSValueInto(vm, ctx, &b, call.Arguments[i+1], 0, nil, &totalElems, maxSHQuoteBytes, "sh.$")
			}
		}
		return b.String()
	}
	cmd := requireJSStringVal(vm, arg0, sig, "command")
	if len(cmd) > maxSHQuoteBytes {
		throwRangeError(vm, vm.Get("RangeError"), fmt.Sprintf("sh.$: output exceeds maximum size of %d bytes", maxSHQuoteBytes))
	}
	return cmd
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

func attachShellResultPrototype(vm *goja.Runtime, obj *goja.Object, stdout string) {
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
		val, err := decodeJSONToJSValue(vm, []byte(s))
		if err != nil {
			panic(vm.NewGoError(fmt.Errorf("shell result .json() parse error: %w", err)))
		}
		return val
	})
	_ = obj.SetPrototype(proto)
}

func makeShellResultObject(vm *goja.Runtime, code int, stdout, stderr string, timedOut bool, durationMs int64) goja.Value {
	obj := vm.NewObject()
	_ = obj.Set("ok", code == 0 && !timedOut)
	_ = obj.Set("code", code)
	_ = obj.Set("stdout", stdout)
	_ = obj.Set("stderr", stderr)
	_ = obj.Set("timedOut", timedOut)
	_ = obj.Set("durationMs", durationMs)
	attachLazyShellOutputAccessors(vm, obj, stdout, stderr)
	attachShellResultPrototype(vm, obj, stdout)
	return obj
}

func makeDetachedShellResultObject(vm *goja.Runtime, jobID int, stdout, stderr string, durationMs int64) goja.Value {
	obj := vm.NewObject()
	_ = obj.Set("detached", true)
	_ = obj.Set("running", true)
	_ = obj.Set("ok", false)
	_ = obj.Set("jobId", jobID)
	_ = obj.Set("code", 0)
	_ = obj.Set("stdout", stdout)
	_ = obj.Set("stderr", stderr)
	_ = obj.Set("timedOut", false)
	_ = obj.Set("durationMs", durationMs)
	_ = obj.Set("elapsedMs", durationMs)
	attachLazyShellOutputAccessors(vm, obj, stdout, stderr)
	attachShellResultPrototype(vm, obj, stdout)
	return obj
}

func resolveShellCommand(cmdStr string) (string, []string) {
	if runtime.GOOS == "windows" {
		if shPath, err := exec.LookPath("sh"); err == nil && shPath != "" {
			return shPath, []string{"-c", cmdStr}
		}
		comspec := strings.TrimSpace(os.Getenv("COMSPEC"))
		if comspec == "" {
			comspec = "cmd.exe"
		}
		return comspec, []string{"/c", cmdStr}
	}
	return cachedLookPath("sh"), []string{"-c", cmdStr}
}

func runShellCmdRaw(ctx context.Context, cwd, cmdStr, stdinStr string) (code int, stdout, stderr string, timedOut bool) {
	bin, args := resolveShellCommand(cmdStr)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = cwd
	configureJobProcessGroup(cmd)
	cmd.WaitDelay = shellCmdWaitDelay
	if stdinStr != "" {
		cmd.Stdin = strings.NewReader(stdinStr)
	}
	outBuf := &cappedSyncBuffer{maxSize: maxJobOutputBytes}
	errBuf := &cappedSyncBuffer{maxSize: maxJobOutputBytes}
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf
	runErr := cmd.Run()
	timedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
	code = 0
	stderr = errBuf.String()
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = -1
			if !timedOut {
				if stderr == "" {
					stderr = runErr.Error()
				} else if !strings.Contains(stderr, runErr.Error()) {
					stderr = strings.TrimRight(stderr, "\n") + "\n" + runErr.Error()
				}
			}
		}
	}
	return code, outBuf.String(), stderr, timedOut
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

// JobSummary is a JSON-serializable snapshot of a background shell job.
type JobSummary struct {
	ID        int    `json:"id"`
	Cmd       string `json:"cmd"`
	Running   bool   `json:"running"`
	Code      int    `json:"code"`
	ElapsedMs int64  `json:"elapsedMs"`
	Bytes     int    `json:"bytes"`
	Tail      string `json:"tail,omitempty"`
}

func (j JobSummary) ToJSON() map[string]any {
	m := map[string]any{
		"id":        j.ID,
		"cmd":       j.Cmd,
		"running":   j.Running,
		"code":      j.Code,
		"elapsedMs": j.ElapsedMs,
		"bytes":     j.Bytes,
	}
	if j.Tail != "" {
		m["tail"] = j.Tail
	}
	return m
}

type cappedSyncBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	maxSize int
	total   int
}

func (b *cappedSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.total += len(p)
	if b.buf.Len() < b.maxSize {
		remain := b.maxSize - b.buf.Len()
		if len(p) <= remain {
			b.buf.Write(p)
		} else {
			b.buf.Write(p[:remain])
		}
	}
	return len(p), nil
}

func (b *cappedSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *cappedSyncBuffer) Total() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.total
}

var errStreamLinesExceeded = errors.New("stream line limit exceeded")

func isStreamWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

// quotaBoundedWriter enforces a per-stream byte cap, charges execLedger.recordReadBytes
// on each write, and optionally stops reading once maxLines lines have been buffered.
// When a limit is exceeded, cancel is invoked immediately so the subprocess terminates.
type quotaBoundedWriter struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	maxBytes int64
	maxLines int
	ledger   *execLedger
	cancel   context.CancelFunc

	written       int64
	started       bool
	newlines      int
	quotaErr      error
	linesExceeded bool
}

func (w *quotaBoundedWriter) chargeLocked(n int64) error {
	if n <= 0 {
		return nil
	}
	checkMaxBytesFirst := w.ledger == nil || (w.maxBytes > 0 && w.maxBytes < maxReadBytesPerExec)
	if checkMaxBytesFirst && w.maxBytes > 0 && w.written+n > w.maxBytes {
		w.quotaErr = formatByteLimitError(w.maxBytes)
		if w.cancel != nil {
			w.cancel()
		}
		return w.quotaErr
	}
	if w.ledger != nil {
		if err := w.ledger.recordReadBytes(n); err != nil {
			w.quotaErr = err
			if w.cancel != nil {
				w.cancel()
			}
			return w.quotaErr
		}
	}
	if !checkMaxBytesFirst && w.maxBytes > 0 && w.written+n > w.maxBytes {
		w.quotaErr = formatByteLimitError(w.maxBytes)
		if w.cancel != nil {
			w.cancel()
		}
		return w.quotaErr
	}
	w.written += n
	return nil
}

func formatByteLimitError(maxBytes int64) error {
	if maxBytes >= 1024*1024 && maxBytes%(1024*1024) == 0 {
		return fmt.Errorf("output byte limit exceeded (%d MiB max)", maxBytes/(1024*1024))
	}
	return fmt.Errorf("output byte limit exceeded (%d bytes max)", maxBytes)
}

func (w *quotaBoundedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.quotaErr != nil {
		return 0, w.quotaErr
	}
	if w.linesExceeded {
		return 0, errStreamLinesExceeded
	}
	if len(p) == 0 {
		return 0, nil
	}

	if w.maxLines <= 0 {
		if err := w.chargeLocked(int64(len(p))); err != nil {
			return 0, err
		}
		w.buf.Write(p)
		return len(p), nil
	}

	rem := p
	if !w.started {
		skip := 0
		for skip < len(rem) && isStreamWhitespace(rem[skip]) {
			skip++
		}
		if skip > 0 {
			if err := w.chargeLocked(int64(skip)); err != nil {
				return 0, err
			}
			rem = rem[skip:]
		}
		if len(rem) == 0 {
			return len(p), nil
		}
		w.started = true
	}

	for len(rem) > 0 {
		if w.newlines < w.maxLines {
			idx := bytes.IndexByte(rem, '\n')
			if idx < 0 {
				if err := w.chargeLocked(int64(len(rem))); err != nil {
					return 0, err
				}
				w.buf.Write(rem)
				return len(p), nil
			}
			seg := rem[:idx+1]
			if err := w.chargeLocked(int64(len(seg))); err != nil {
				return 0, err
			}
			w.buf.Write(seg)
			w.newlines++
			rem = rem[idx+1:]
			continue
		}

		// We already buffered maxLines complete lines; check if any non-whitespace
		// content follows (meaning there are strictly more than maxLines lines).
		for i := range len(rem) {
			if !isStreamWhitespace(rem[i]) {
				w.linesExceeded = true
				if w.cancel != nil {
					w.cancel()
				}
				return len(p) - len(rem), errStreamLinesExceeded
			}
		}
		// Trailing whitespace only: charge against quota without buffering.
		if err := w.chargeLocked(int64(len(rem))); err != nil {
			return 0, err
		}
		return len(p), nil
	}

	return len(p), nil
}

func (w *quotaBoundedWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func (w *quotaBoundedWriter) status() (quotaErr error, linesExceeded bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.quotaErr, w.linesExceeded
}

type tailSnippet struct {
	data           string
	lines          int
	empty          bool
	trimmedToEmpty bool
	truncatedNonWS bool
}

func tailLinesSlice(data []byte, maxLines int) ([]byte, int) {
	if maxLines <= 0 {
		return nil, 0
	}
	newlines := 0
	for i := len(data) - 1; i >= 0; i-- {
		if data[i] == '\n' {
			newlines++
			if newlines == maxLines {
				return data[i+1:], maxLines
			}
		}
	}
	return data, newlines + 1
}

func boundTailSuffix(data []byte, maxBytes int) (string, bool) {
	if len(data) <= maxBytes {
		return string(data), false
	}
	cut := len(data) - maxBytes
	// Align cut backward to a UTF-8 rune start (at most 3 bytes for valid UTF-8).
	minCut := max(cut-3, 0)
	for cut > minCut && !utf8.RuneStart(data[cut]) {
		cut--
	}
	// If data[cut:] starts with a non-whitespace rune, TrimLeftFunc will stop at
	// data[cut] regardless of data[:cut], and len(data[cut:]) >= maxBytes.
	if r, _ := utf8.DecodeRune(data[cut:]); !unicode.IsSpace(r) {
		return string(data[cut:]), false
	}
	hasNonWS := false
	for i := cut; i > 0; {
		r, size := utf8.DecodeLastRune(data[:i])
		if !unicode.IsSpace(r) {
			hasNonWS = true
			break
		}
		i -= size
	}
	return string(data[cut:]), hasNonWS
}

func finalizeTail(s string, truncatedNonWS bool, maxBytes int) string {
	if truncatedNonWS {
		s = strings.TrimRightFunc(s, unicode.IsSpace)
	} else {
		s = strings.TrimSpace(s)
	}
	if len(s) > maxBytes {
		s = s[len(s)-maxBytes:]
	}
	return s
}

func (b *cappedSyncBuffer) tail(maxLines, maxBytes int, trimTrailingNewlines, trimTrailingSpace, stripOneTrailingNewline bool) tailSnippet {
	b.mu.Lock()
	defer b.mu.Unlock()

	raw := b.buf.Bytes()
	if len(raw) == 0 {
		return tailSnippet{empty: true}
	}

	d := raw
	if trimTrailingNewlines {
		d = bytes.TrimRight(d, "\n")
		if len(d) == 0 {
			return tailSnippet{empty: false, trimmedToEmpty: true}
		}
	} else if stripOneTrailingNewline && d[len(d)-1] == '\n' {
		d = d[:len(d)-1]
	}

	slice, lineCount := tailLinesSlice(d, maxLines)
	if trimTrailingSpace {
		slice = bytes.TrimRightFunc(slice, unicode.IsSpace)
	}
	suffix, truncatedNonWS := boundTailSuffix(slice, maxBytes)
	return tailSnippet{
		data:           suffix,
		lines:          lineCount,
		empty:          false,
		truncatedNonWS: truncatedNonWS,
	}
}

func buildJobTail(stdout, stderr *cappedSyncBuffer) string {
	errTail := stderr.tail(jobTailMaxLines, jobTailMaxBytes, true, true, false)
	if errTail.empty {
		outTail := stdout.tail(jobTailMaxLines, jobTailMaxBytes, true, true, false)
		if outTail.empty {
			return ""
		}
		return finalizeTail(outTail.data, outTail.truncatedNonWS, jobTailMaxBytes)
	}

	if errTail.lines >= jobTailMaxLines {
		return finalizeTail(errTail.data, errTail.truncatedNonWS, jobTailMaxBytes)
	}

	if len(errTail.data) >= jobTailMaxBytes {
		return errTail.data[len(errTail.data)-jobTailMaxBytes:]
	}

	remLines := jobTailMaxLines - 1 - errTail.lines
	var b strings.Builder
	truncatedNonWS := false
	if remLines > 0 {
		outTail := stdout.tail(remLines, jobTailMaxBytes, false, false, true)
		if !outTail.empty {
			truncatedNonWS = outTail.truncatedNonWS
			b.WriteString(outTail.data)
			b.WriteByte('\n')
		}
	}
	b.WriteString("[stderr]")
	if !errTail.trimmedToEmpty {
		b.WriteByte('\n')
		b.WriteString(errTail.data)
	}
	return finalizeTail(b.String(), truncatedNonWS, jobTailMaxBytes)
}

type bgJob struct {
	id            int
	sessionID     string
	canonicalRoot string
	cmd           string
	startedAt     time.Time
	doneAt        time.Time
	done          chan struct{}
	cmdProc       *exec.Cmd
	cancel        context.CancelFunc
	stdout        *cappedSyncBuffer
	stderr        *cappedSyncBuffer

	mu                 sync.Mutex
	running            bool
	code               int
	finalSummary       JobSummary
	finalSummaryCached bool
}

func (j *bgJob) ownedBy(sessionID, canonicalRoot string) bool {
	return j.sessionID == sessionID && j.canonicalRoot == canonicalRoot
}

func (j *bgJob) summary(includeTail bool) JobSummary {
	j.mu.Lock()
	running := j.running
	code := j.code
	doneAt := j.doneAt
	if !running && includeTail && j.finalSummaryCached {
		cached := j.finalSummary
		j.mu.Unlock()
		return cached
	}
	j.mu.Unlock()

	elapsed := time.Since(j.startedAt).Milliseconds()
	if !running && !doneAt.IsZero() {
		elapsed = doneAt.Sub(j.startedAt).Milliseconds()
	}
	cmdShort := strings.TrimSpace(strings.ReplaceAll(j.cmd, "\n", " "))
	if len(cmdShort) > 80 {
		cmdShort = cmdShort[:80] + "..."
	}
	totalBytes := j.stdout.Total() + j.stderr.Total()
	tailStr := ""
	if includeTail {
		tailStr = buildJobTail(j.stdout, j.stderr)
	}
	sum := JobSummary{
		ID:        j.id,
		Cmd:       cmdShort,
		Running:   running,
		Code:      code,
		ElapsedMs: elapsed,
		Bytes:     totalBytes,
		Tail:      tailStr,
	}
	if !running && includeTail {
		j.mu.Lock()
		if !j.running && !j.finalSummaryCached {
			j.finalSummary = sum
			j.finalSummaryCached = true
		}
		j.mu.Unlock()
	}
	return sum
}

type jobManager struct {
	mu           sync.Mutex
	seq          int
	starting     atomic.Int64
	runningCount atomic.Int64
	maxLifetime  time.Duration // optional override for tests; defaults to defaultJobMaxLifetime when <= 0
	jobs         map[int]*bgJob
	running      map[int]*bgJob
}

var globalJobs = newJobManager()

func newJobManager() *jobManager {
	return &jobManager{
		jobs:    make(map[int]*bgJob),
		running: make(map[int]*bgJob),
	}
}

func (m *jobManager) registerJobLocked(j *bgJob) {
	m.jobs[j.id] = j
	if j.running {
		m.running[j.id] = j
		m.runningCount.Store(int64(len(m.running)))
	}
}

func (m *jobManager) markJobFinished(j *bgJob, code int, doneAt time.Time) {
	j.mu.Lock()
	j.code = code
	j.running = false
	j.doneAt = doneAt
	j.mu.Unlock()

	m.mu.Lock()
	delete(m.running, j.id)
	m.runningCount.Store(int64(len(m.running)))
	m.mu.Unlock()
}

func (m *jobManager) HasRunningJobs() bool {
	if m == nil {
		return false
	}
	return m.starting.Load() > 0 || m.runningCount.Load() > 0
}

func (m *jobManager) pruneFinishedLocked() {
	for len(m.jobs) >= maxRetainedJobs {
		var oldestID int
		var oldestTime time.Time
		for id, j := range m.jobs {
			j.mu.Lock()
			r := j.running
			t := j.doneAt
			j.mu.Unlock()
			if r {
				continue
			}
			if oldestID == 0 || t.Before(oldestTime) {
				oldestID = id
				oldestTime = t
			}
		}
		if oldestID == 0 {
			break
		}
		delete(m.jobs, oldestID)
	}
}

func (m *jobManager) Spawn(sessionID, canonicalRoot, command, stdinStr string) (*bgJob, error) {
	// Phase 1: reserve a concurrency slot and allocate a job ID under m.mu.
	m.mu.Lock()
	if len(m.running)+int(m.starting.Load()) >= maxConcurrentJobs {
		m.mu.Unlock()
		return nil, fmt.Errorf("background job cap reached (%d running — wait or kill existing jobs via sh.jobs()/sh.kill(id))", maxConcurrentJobs)
	}
	m.starting.Add(1)
	m.pruneFinishedLocked()
	m.seq++
	id := m.seq
	lifetime := m.maxLifetime
	if lifetime <= 0 {
		lifetime = defaultJobMaxLifetime
	}
	m.mu.Unlock()

	// Phase 2: construct and start the child process without holding m.mu.
	ctx, cancel := context.WithTimeout(context.Background(), lifetime)
	bin, args := resolveShellCommand(command)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = canonicalRoot
	configureJobProcessGroup(cmd)
	cmd.WaitDelay = shellCmdWaitDelay
	if stdinStr != "" {
		cmd.Stdin = strings.NewReader(stdinStr)
	}
	outBuf := &cappedSyncBuffer{maxSize: maxJobOutputBytes}
	errBuf := &cappedSyncBuffer{maxSize: maxJobOutputBytes}
	cmd.Stdout = outBuf
	cmd.Stderr = errBuf

	startErr := cmd.Start()

	// Phase 3: register the started job before releasing the starting reservation.
	m.mu.Lock()
	if startErr != nil {
		m.starting.Add(-1)
		cancel()
		m.mu.Unlock()
		return nil, fmt.Errorf("failed to start job: %w", startErr)
	}
	m.pruneFinishedLocked()
	job := &bgJob{
		id:            id,
		sessionID:     sessionID,
		canonicalRoot: canonicalRoot,
		cmd:           command,
		startedAt:     time.Now(),
		done:          make(chan struct{}),
		cmdProc:       cmd,
		cancel:        cancel,
		stdout:        outBuf,
		stderr:        errBuf,
		running:       true,
	}
	m.registerJobLocked(job)
	m.starting.Add(-1)
	m.mu.Unlock()

	go func() {
		err := cmd.Wait()
		code := 0
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				code = exitErr.ExitCode()
			} else {
				code = -1
			}
		}
		m.markJobFinished(job, code, time.Now())
		cancel()
		close(job.done)
	}()

	return job, nil
}

func (m *jobManager) List(sessionID, canonicalRoot string) []JobSummary {
	m.mu.Lock()
	jobs := make([]*bgJob, 0, len(m.jobs))
	for _, j := range m.jobs {
		if j.ownedBy(sessionID, canonicalRoot) {
			jobs = append(jobs, j)
		}
	}
	m.mu.Unlock()

	out := make([]JobSummary, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, j.summary(true))
	}
	// Sort by ascending ID for deterministic output
	for i := 1; i < len(out); i++ {
		for k := i; k > 0 && out[k].ID < out[k-1].ID; k-- {
			out[k], out[k-1] = out[k-1], out[k]
		}
	}
	return out
}

func (m *jobManager) RunningSummaries(sessionID, canonicalRoot string) []JobSummary {
	if m == nil || m.runningCount.Load() == 0 {
		return nil
	}
	m.mu.Lock()
	if len(m.running) == 0 {
		m.mu.Unlock()
		return nil
	}
	var jobs []*bgJob
	for _, j := range m.running {
		if j.ownedBy(sessionID, canonicalRoot) {
			jobs = append(jobs, j)
		}
	}
	m.mu.Unlock()
	if len(jobs) == 0 {
		return nil
	}

	running := make([]JobSummary, 0, len(jobs))
	for _, j := range jobs {
		sum := j.summary(false)
		if sum.Running {
			running = append(running, sum)
		}
	}
	if len(running) == 0 {
		return nil
	}
	for i := 1; i < len(running); i++ {
		for k := i; k > 0 && running[k].ID < running[k-1].ID; k-- {
			running[k], running[k-1] = running[k-1], running[k]
		}
	}
	return running
}

func (m *jobManager) Wait(ctx context.Context, sessionID, canonicalRoot string, id int, waitMs int) (map[string]any, error) {
	m.mu.Lock()
	job, ok := m.jobs[id]
	m.mu.Unlock()
	if !ok || !job.ownedBy(sessionID, canonicalRoot) {
		return nil, fmt.Errorf("unknown job id %d", id)
	}
	waitMs = max(waitMs, 0)
	if waitMs == 0 {
		waitMs = 5000
	}
	waitMs = min(waitMs, maxTimeoutMs)

	timer := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
	defer timer.Stop()

	select {
	case <-job.done:
	case <-timer.C:
	case <-ctx.Done():
	}

	sum := job.summary(false)
	outStr := job.stdout.String()
	errStr := job.stderr.String()
	return map[string]any{
		"jobId":     sum.ID,
		"done":      !sum.Running,
		"running":   sum.Running,
		"ok":        !sum.Running && sum.Code == 0,
		"code":      sum.Code,
		"elapsedMs": sum.ElapsedMs,
		"stdout":    outStr,
		"stderr":    errStr,
	}, nil
}

func makeWaitResultObject(vm *goja.Runtime, res map[string]any) *goja.Object {
	obj := vm.NewObject()
	_ = obj.Set("jobId", res["jobId"])
	_ = obj.Set("done", res["done"])
	_ = obj.Set("running", res["running"])
	_ = obj.Set("ok", res["ok"])
	_ = obj.Set("code", res["code"])
	_ = obj.Set("elapsedMs", res["elapsedMs"])
	stdout, _ := res["stdout"].(string)
	stderr, _ := res["stderr"].(string)
	_ = obj.Set("stdout", stdout)
	_ = obj.Set("stderr", stderr)
	attachLazyShellOutputAccessors(vm, obj, stdout, stderr)
	return obj
}

func (m *jobManager) Kill(sessionID, canonicalRoot string, id int) (map[string]any, error) {
	m.mu.Lock()
	job, ok := m.jobs[id]
	m.mu.Unlock()
	if !ok || !job.ownedBy(sessionID, canonicalRoot) {
		return nil, fmt.Errorf("unknown job id %d", id)
	}
	job.mu.Lock()
	wasRunning := job.running
	proc := job.cmdProc.Process
	job.mu.Unlock()

	if wasRunning {
		_ = killJobProcessTree(proc)
		job.cancel()
		timer := time.NewTimer(jobKillWaitTimeout)
		defer timer.Stop()
		select {
		case <-job.done:
		case <-timer.C:
		}
	}
	sum := job.summary(false)
	return map[string]any{
		"jobId":      sum.ID,
		"killed":     true,
		"wasRunning": wasRunning,
		"running":    sum.Running,
		"code":       sum.Code,
	}, nil
}

func killJobs(jobs []*bgJob) {
	if len(jobs) == 0 {
		return
	}
	active := make([]*bgJob, 0, len(jobs))
	for _, job := range jobs {
		job.mu.Lock()
		wasRunning := job.running
		proc := job.cmdProc.Process
		job.mu.Unlock()
		if !wasRunning {
			continue
		}
		_ = killJobProcessTree(proc)
		job.cancel()
		active = append(active, job)
	}
	if len(active) == 0 {
		return
	}
	timer := time.NewTimer(jobKillWaitTimeout)
	defer timer.Stop()
	for _, job := range active {
		select {
		case <-job.done:
		case <-timer.C:
			return
		}
	}
}

func (m *jobManager) KillAll() {
	if m == nil {
		return
	}
	m.mu.Lock()
	jobs := make([]*bgJob, 0, len(m.running))
	for _, j := range m.running {
		jobs = append(jobs, j)
	}
	m.mu.Unlock()
	killJobs(jobs)
}

func (m *jobManager) KillBySession(sessionID string) {
	if m == nil || sessionID == "" || m.runningCount.Load() == 0 {
		return
	}
	m.mu.Lock()
	var jobs []*bgJob
	for _, j := range m.running {
		if j.sessionID == sessionID {
			jobs = append(jobs, j)
		}
	}
	m.mu.Unlock()
	killJobs(jobs)
}

func (m *jobManager) Remove(id int) {
	m.mu.Lock()
	delete(m.jobs, id)
	delete(m.running, id)
	m.runningCount.Store(int64(len(m.running)))
	m.mu.Unlock()
}

// RunWithDetach runs command and detaches into globalJobs if still running after detachAfterMs.
func (m *jobManager) RunWithDetach(ctx context.Context, sessionID, canonicalRoot, command, stdinStr string, detachAfterMs int) (detached bool, job *bgJob, code int, stdout, stderr string, timedOut bool, err error) {
	job, err = m.Spawn(sessionID, canonicalRoot, command, stdinStr)
	if err != nil {
		return false, nil, -1, "", "", false, err
	}
	timer := time.NewTimer(time.Duration(detachAfterMs) * time.Millisecond)
	defer timer.Stop()

	select {
	case <-job.done:
		job.mu.Lock()
		c := job.code
		job.mu.Unlock()
		outStr := job.stdout.String()
		errStr := job.stderr.String()
		m.Remove(job.id)
		return false, nil, c, outStr, errStr, false, nil
	case <-timer.C:
		return true, job, 0, job.stdout.String(), job.stderr.String(), false, nil
	case <-ctx.Done():
		_, _ = m.Kill(sessionID, canonicalRoot, job.id)
		outStr := job.stdout.String()
		errStr := job.stderr.String()
		m.Remove(job.id)
		return false, nil, -1, outStr, errStr, errors.Is(ctx.Err(), context.DeadlineExceeded), nil
	}
}
