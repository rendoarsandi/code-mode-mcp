package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

const (
	maxShellCallsPerExec    = 40
	maxNetCallsPerExec      = 40
	maxReadBytesPerExec     = 64 << 20 // 64 MiB per invocation
	maxStatScanBytesPerExec = 64 << 20 // 64 MiB per invocation for fs.stat line counting
)

type byteQuotaKind uint8

const (
	byteQuotaRead byteQuotaKind = iota
	byteQuotaStatScan
)

type failedCheckEntry struct {
	Command  string
	Code     int
	TimedOut bool
	Summary  string
	OutputId string
}

// execLedger tracks per-invocation shell/net/read quotas, completed mutating/shell steps, and any failed sh.check / sh.checkAll checks.
type execLedger struct {
	mu             sync.Mutex
	shellCalls     int
	netCalls       int
	fileReadBytes  int64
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

func (l *execLedger) remainingBytes(kind byteQuotaKind, limit int64) int64 {
	if l == nil {
		return limit
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var used int64
	if kind == byteQuotaStatScan {
		used = l.statScanBytes
	} else {
		used = l.fileReadBytes
	}
	rem := limit - used
	if rem < 0 {
		return 0
	}
	return rem
}

func (l *execLedger) recordBytes(kind byteQuotaKind, n, limit int64) bool {
	if n <= 0 {
		return false
	}
	if l == nil {
		return n > limit
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if kind == byteQuotaStatScan {
		l.statScanBytes += n
		return l.statScanBytes > limit
	}
	l.fileReadBytes += n
	return l.fileReadBytes > limit
}

var errReadQuotaExceeded = errors.New("file read byte quota exceeded")

func readQuotaExceededError() error {
	return fmt.Errorf("%w (%d MiB max per invocation)", errReadQuotaExceeded, maxReadBytesPerExec/(1024*1024))
}

func (l *execLedger) remainingReadBytes() int64 {
	return l.remainingBytes(byteQuotaRead, maxReadBytesPerExec)
}

func (l *execLedger) recordReadBytes(n int64) error {
	if l.recordBytes(byteQuotaRead, n, maxReadBytesPerExec) {
		return readQuotaExceededError()
	}
	return nil
}

var errStatScanQuotaExceeded = errors.New("stat line-scan byte quota exceeded")

func (l *execLedger) remainingStatScanBytes() int64 {
	return l.remainingBytes(byteQuotaStatScan, maxStatScanBytesPerExec)
}

func (l *execLedger) recordStatScanBytes(n int64) error {
	if l.recordBytes(byteQuotaStatScan, n, maxStatScanBytesPerExec) {
		return errStatScanQuotaExceeded
	}
	return nil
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
