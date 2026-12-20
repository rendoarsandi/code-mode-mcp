package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxConcurrentJobs = 8
	maxRetainedJobs   = 32
	maxJobOutputBytes = 2 << 20  // 2 MiB per job stream
	maxGitStderrBytes = 64 << 10 // 64 KiB for git stderr messages
	jobTailMaxLines   = 8
	jobTailMaxBytes   = 300
)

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
	id        int
	cmd       string
	startedAt time.Time
	doneAt    time.Time
	done      chan struct{}
	cmdProc   *exec.Cmd
	cancel    context.CancelFunc
	stdout    *cappedSyncBuffer
	stderr    *cappedSyncBuffer

	mu                 sync.Mutex
	running            bool
	code               int
	finalSummary       JobSummary
	finalSummaryCached bool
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

func (m *jobManager) Spawn(cwd, command, stdinStr string) (*bgJob, error) {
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
	m.mu.Unlock()

	// Phase 2: construct and start the child process without holding m.mu.
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = cwd
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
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
		id:        id,
		cmd:       command,
		startedAt: time.Now(),
		done:      make(chan struct{}),
		cmdProc:   cmd,
		cancel:    cancel,
		stdout:    outBuf,
		stderr:    errBuf,
		running:   true,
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

func (m *jobManager) List() []JobSummary {
	m.mu.Lock()
	jobs := make([]*bgJob, 0, len(m.jobs))
	for _, j := range m.jobs {
		jobs = append(jobs, j)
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

func (m *jobManager) RunningSummaries() []JobSummary {
	if m == nil || m.runningCount.Load() == 0 {
		return nil
	}
	m.mu.Lock()
	if len(m.running) == 0 {
		m.mu.Unlock()
		return nil
	}
	jobs := make([]*bgJob, 0, len(m.running))
	for _, j := range m.running {
		jobs = append(jobs, j)
	}
	m.mu.Unlock()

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

func (m *jobManager) Wait(ctx context.Context, id int, waitMs int) (map[string]any, error) {
	m.mu.Lock()
	job, ok := m.jobs[id]
	m.mu.Unlock()
	if !ok {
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
		"output":    combineStdoutStderr(outStr, errStr),
	}, nil
}

func (m *jobManager) Kill(id int) (map[string]any, error) {
	m.mu.Lock()
	job, ok := m.jobs[id]
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown job id %d", id)
	}
	job.mu.Lock()
	wasRunning := job.running
	proc := job.cmdProc.Process
	job.mu.Unlock()

	if wasRunning && proc != nil {
		if err := syscall.Kill(-proc.Pid, syscall.SIGKILL); err != nil {
			_ = proc.Kill()
		}
		job.cancel()
		select {
		case <-job.done:
		case <-time.After(1500 * time.Millisecond):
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

func (m *jobManager) Remove(id int) {
	m.mu.Lock()
	delete(m.jobs, id)
	delete(m.running, id)
	m.runningCount.Store(int64(len(m.running)))
	m.mu.Unlock()
}

// RunWithDetach runs command and detaches into globalJobs if still running after detachAfterMs.
func (m *jobManager) RunWithDetach(ctx context.Context, cwd, command, stdinStr string, detachAfterMs int) (detached bool, job *bgJob, code int, stdout, stderr string, timedOut bool, err error) {
	job, err = m.Spawn(cwd, command, stdinStr)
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
		_, _ = m.Kill(job.id)
		outStr := job.stdout.String()
		errStr := job.stderr.String()
		m.Remove(job.id)
		return false, nil, -1, outStr, errStr, errors.Is(ctx.Err(), context.DeadlineExceeded), nil
	}
}
