package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func referenceJobTail(stdout, stderr string) string {
	combined := combineStdoutStderr(stdout, stderr)
	lines := strings.Split(strings.TrimRight(combined, "\n"), "\n")
	if len(lines) > 8 {
		lines = lines[len(lines)-8:]
	}
	tailStr := strings.TrimSpace(strings.Join(lines, "\n"))
	if len(tailStr) > 300 {
		tailStr = tailStr[len(tailStr)-300:]
	}
	return tailStr
}

func makeCappedBuf(s string) *cappedSyncBuffer {
	b := &cappedSyncBuffer{maxSize: maxJobOutputBytes}
	if len(s) > 0 {
		_, _ = b.Write([]byte(s))
	}
	return b
}

func makeFinishedJobManagerWith4MiBJobs(n int) *jobManager {
	m := newJobManager()
	outPayload := make([]byte, maxJobOutputBytes)
	errPayload := make([]byte, maxJobOutputBytes)
	line := []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcde\n")
	for off := 0; off < len(outPayload); off += len(line) {
		copy(outPayload[off:], line)
	}
	errLine := []byte("WARN: sample stderr diagnostic line with details 1234567890abcd\n")
	for off := 0; off < len(errPayload); off += len(errLine) {
		copy(errPayload[off:], errLine)
	}

	now := time.Now()
	for i := 1; i <= n; i++ {
		outBuf := &cappedSyncBuffer{maxSize: maxJobOutputBytes}
		errBuf := &cappedSyncBuffer{maxSize: maxJobOutputBytes}
		_, _ = outBuf.Write(outPayload)
		_, _ = errBuf.Write(errPayload)
		doneCh := make(chan struct{})
		close(doneCh)
		m.jobs[i] = &bgJob{
			id:        i,
			cmd:       fmt.Sprintf("finished-job-%d", i),
			startedAt: now.Add(-time.Duration(n-i+1) * time.Second),
			doneAt:    now.Add(-time.Duration(n-i) * time.Second),
			done:      doneCh,
			stdout:    outBuf,
			stderr:    errBuf,
			running:   false,
			code:      0,
		}
	}
	m.seq = n
	return m
}

func TestBuildJobTailEquivalence(t *testing.T) {
	cases := []struct {
		name   string
		stdout string
		stderr string
	}{
		{name: "both empty", stdout: "", stderr: ""},
		{name: "stdout single line no newline", stdout: "hello world", stderr: ""},
		{name: "stdout single line with newline", stdout: "hello world\n", stderr: ""},
		{name: "stdout multiple trailing newlines", stdout: "a\nb\n\n\n", stderr: ""},
		{name: "stdout only newlines", stdout: "\n\n\n", stderr: ""},
		{name: "stdout only spaces", stdout: "   \t  \n  ", stderr: ""},
		{name: "stdout 10 lines", stdout: "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n", stderr: ""},
		{name: "stdout trailing spaces after final line", stdout: "line1\nline2   \t  ", stderr: ""},
		{name: "stdout trailing spaces before trailing newlines", stdout: "line1\nline2   \n\n", stderr: ""},
		{name: "stdout single line over 300 bytes", stdout: strings.Repeat("a", 500), stderr: ""},
		{name: "stdout single line over 300 bytes with trailing spaces", stdout: strings.Repeat("a", 500) + strings.Repeat(" ", 400), stderr: ""},
		{name: "stdout leading spaces over 300 bytes then text", stdout: strings.Repeat(" ", 400) + "tail", stderr: ""},
		{name: "stdout non-space then spaces over 300 bytes then text", stdout: "x" + strings.Repeat(" ", 400) + "tail", stderr: ""},
		{name: "stdout 2MiB single line", stdout: strings.Repeat("z", maxJobOutputBytes), stderr: ""},
		{name: "stdout utf8 around 300 byte boundary", stdout: strings.Repeat("é", 200), stderr: ""},
		{name: "stdout unicode spaces around boundary", stdout: "x" + strings.Repeat("\u00a0", 200) + "end", stderr: ""},
		{name: "stdout all unicode spaces around boundary", stdout: strings.Repeat("\u00a0", 200) + "end", stderr: ""},
		{name: "stderr only single line", stdout: "", stderr: "boom\n"},
		{name: "stderr only single newline", stdout: "", stderr: "\n"},
		{name: "stderr only multiple newlines", stdout: "", stderr: "\n\n\n"},
		{name: "stderr only spaces and newline", stdout: "", stderr: "   \n"},
		{name: "stderr 7 lines", stdout: "", stderr: "e1\ne2\ne3\ne4\ne5\ne6\ne7\n"},
		{name: "stderr 8 lines", stdout: "", stderr: "e1\ne2\ne3\ne4\ne5\ne6\ne7\ne8\n"},
		{name: "stderr 9 lines", stdout: "", stderr: "e1\ne2\ne3\ne4\ne5\ne6\ne7\ne8\ne9\n"},
		{name: "stderr 8 lines of spaces", stdout: "out\n", stderr: " \n \n \n \n \n \n \n \n"},
		{name: "stderr over 300 bytes", stdout: "out\n", stderr: strings.Repeat("e", 400) + "\n"},
		{name: "stderr over 300 bytes with leading spaces", stdout: "out\n", stderr: strings.Repeat(" ", 350) + "end\n"},
		{name: "both stdout no trailing newline and stderr", stdout: "out1\nout2", stderr: "err1\n"},
		{name: "both stdout with trailing newline and stderr", stdout: "out1\nout2\n", stderr: "err1\n"},
		{name: "both stdout multiple trailing newlines and stderr", stdout: "out1\n\n\n", stderr: "err1\n"},
		{name: "both stdout single newline and stderr", stdout: "\n", stderr: "err1\n"},
		{name: "both stdout single newline and stderr only newlines", stdout: "\n", stderr: "\n\n"},
		{name: "both stdout 8 lines and stderr only newlines", stdout: "1\n2\n3\n4\n5\n6\n7\n8\n", stderr: "\n\n"},
		{name: "both stdout 8 lines no trailing newline and stderr only newlines", stdout: "1\n2\n3\n4\n5\n6\n7\n8", stderr: "\n"},
		{name: "both stdout 8 lines and stderr spaces", stdout: "1\n2\n3\n4\n5\n6\n7\n8\n", stderr: "   \n"},
		{name: "both stdout trailing spaces and stderr", stdout: "hello   \n", stderr: "err"},
		{name: "both stdout only spaces and stderr", stdout: "   \n", stderr: "err"},
		{name: "both stdout 400 spaces and stderr", stdout: strings.Repeat(" ", 400), stderr: "err"},
		{name: "both stdout x plus 400 spaces and stderr", stdout: "x" + strings.Repeat(" ", 400), stderr: "err"},
		{name: "both stdout 10 lines and stderr 7 lines", stdout: "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n", stderr: "e1\ne2\ne3\ne4\ne5\ne6\ne7\n"},
		{name: "both stdout 10 lines and stderr 6 lines", stdout: "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n", stderr: "e1\ne2\ne3\ne4\ne5\ne6\n"},
		{name: "both stdout 10 lines and stderr leading newlines", stdout: "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n", stderr: "\n\nerr\n"},
		{name: "both stdout huge line and stderr", stdout: strings.Repeat("a", 1024) + "\n", stderr: "err\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := buildJobTail(makeCappedBuf(tc.stdout), makeCappedBuf(tc.stderr))
			want := referenceJobTail(tc.stdout, tc.stderr)
			if got != want {
				t.Fatalf("mismatch for %s:\n got: %q (len=%d)\nwant: %q (len=%d)", tc.name, got, len(got), want, len(want))
			}
		})
	}

	// Randomized equivalence check over diverse alphabet including newlines, spaces, tabs, and multi-byte UTF-8.
	rng := rand.New(rand.NewSource(42))
	tokens := []string{"", "a", "bcdef", " ", "\t", "\n", "\n\n", "  \n", "é", "\u00a0", strings.Repeat("x", 120), strings.Repeat(" ", 120)}
	genStream := func() string {
		n := rng.Intn(18)
		var b strings.Builder
		for range n {
			b.WriteString(tokens[rng.Intn(len(tokens))])
		}
		return b.String()
	}
	for i := range 500 {
		outStr := genStream()
		errStr := genStream()
		got := buildJobTail(makeCappedBuf(outStr), makeCappedBuf(errStr))
		want := referenceJobTail(outStr, errStr)
		if got != want {
			t.Fatalf("random case %d mismatch:\nstdout=%q\nstderr=%q\n got=%q\nwant=%q", i, outStr, errStr, got, want)
		}
	}
}

func TestJobManagerRunningSummaries(t *testing.T) {
	// 1. Empty manager returns nil slice.
	m := newJobManager()
	if got := m.RunningSummaries("", ""); got != nil {
		t.Fatalf("expected nil for empty manager, got %#v", got)
	}

	// 2. Manager with only finished jobs returns nil slice.
	mFinished := makeFinishedJobManagerWith4MiBJobs(4)
	if got := mFinished.RunningSummaries("", ""); got != nil {
		t.Fatalf("expected nil when all jobs finished, got %#v", got)
	}

	// 3. Mixed running and finished jobs: returns only running jobs, sorted by ascending ID, with empty Tail and accurate Bytes.
	now := time.Now()
	addJob := func(id int, running bool, cmd, outStr, errStr string) *bgJob {
		doneCh := make(chan struct{})
		if !running {
			close(doneCh)
		}
		j := &bgJob{
			id:        id,
			cmd:       cmd,
			startedAt: now.Add(-150 * time.Millisecond),
			done:      doneCh,
			stdout:    makeCappedBuf(outStr),
			stderr:    makeCappedBuf(errStr),
			running:   running,
		}
		if !running {
			j.doneAt = now.Add(-50 * time.Millisecond)
		}
		m.mu.Lock()
		m.registerJobLocked(j)
		m.mu.Unlock()
		return j
	}
	addJob(10, true, "cmd-10", "out10\n", "err10\n")
	addJob(3, false, "cmd-3", "out3\n", "")
	addJob(2, true, "cmd-2", "hello", "")
	addJob(7, false, "cmd-7", "", "err7")
	addJob(5, true, "cmd-5", "", "warn5\n")

	got := m.RunningSummaries("", "")
	if len(got) != 3 {
		t.Fatalf("expected 3 running summaries, got %d: %+v", len(got), got)
	}
	wantIDs := []int{2, 5, 10}
	wantBytes := []int{len("hello"), len("warn5\n"), len("out10\n") + len("err10\n")}
	for i, s := range got {
		if s.ID != wantIDs[i] || !s.Running || s.Tail != "" || s.Bytes != wantBytes[i] {
			t.Fatalf("unexpected running summary[%d]: %+v", i, s)
		}
	}

	// 4. Concurrent completion race check: RunningSummaries never returns Running==false.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 200 {
			for _, s := range m.RunningSummaries("", "") {
				if !s.Running {
					t.Errorf("RunningSummaries returned non-running job: %+v", s)
				}
			}
		}
	}()
	for _, id := range []int{2, 5, 10} {
		j := m.jobs[id]
		m.markJobFinished(j, 0, time.Now())
		close(j.done)
	}
	wg.Wait()
	if after := m.RunningSummaries("", ""); after != nil {
		t.Fatalf("expected nil after all jobs completed, got %#v", after)
	}
}

func TestJobManagerListWaitKillAndFormatExecResult(t *testing.T) {
	m := newJobManager()
	dir := t.TempDir()

	j1, err := m.Spawn("", dir, "printf 'out1\\nout2\\n'; printf 'err1\\n' >&2", "")
	if err != nil {
		t.Fatalf("spawn j1: %v", err)
	}
	waitRes, err := m.Wait(context.Background(), "", dir, j1.id, 3000)
	if err != nil {
		t.Fatalf("wait j1: %v", err)
	}
	if waitRes["done"] != true || waitRes["running"] != false || waitRes["ok"] != true || waitRes["code"] != 0 {
		t.Fatalf("unexpected wait result: %+v", waitRes)
	}
	if waitRes["stdout"] != "out1\nout2\n" || waitRes["stderr"] != "err1\n" {
		t.Fatalf("unexpected wait output streams: %+v", waitRes)
	}
	if _, hasOutput := waitRes["output"]; hasOutput {
		t.Fatalf("jobManager.Wait should omit enumerable output key (exposed lazily on JS object): %+v", waitRes)
	}

	j2, err := m.Spawn("", dir, "sleep 10", "")
	if err != nil {
		t.Fatalf("spawn j2: %v", err)
	}
	defer func() { _, _ = m.Kill("", dir, j2.id) }()

	list := m.List("", dir)
	if len(list) != 2 || list[0].ID != j1.id || list[1].ID != j2.id {
		t.Fatalf("unexpected List order/len: %+v", list)
	}
	wantTail := referenceJobTail("out1\nout2\n", "err1\n")
	if list[0].Tail != wantTail || list[0].Running || list[0].Bytes != len("out1\nout2\n")+len("err1\n") {
		t.Fatalf("unexpected List[0]: %+v (want tail %q)", list[0], wantTail)
	}
	if !list[1].Running {
		t.Fatalf("expected List[1] running: %+v", list[1])
	}

	running := m.RunningSummaries("", dir)
	if len(running) != 1 || running[0].ID != j2.id || !running[0].Running || running[0].Tail != "" {
		t.Fatalf("unexpected RunningSummaries: %+v", running)
	}

	formatted := formatExecResult(ExecResult{
		DurationMs:  5,
		RunningJobs: running,
	})
	wantSubstr := fmt.Sprintf("[running jobs: #%d %q (%dms)]", j2.id, "sleep 10", running[0].ElapsedMs)
	if !strings.Contains(formatted, wantSubstr) {
		t.Fatalf("formatExecResult missing %q:\n%s", wantSubstr, formatted)
	}

	killRes, err := m.Kill("", dir, j2.id)
	if err != nil {
		t.Fatalf("kill j2: %v", err)
	}
	if killRes["jobId"] != j2.id || killRes["killed"] != true || killRes["wasRunning"] != true || killRes["running"] != false {
		t.Fatalf("unexpected kill result: %+v", killRes)
	}
}

func TestRetainedJobsAllocationRegression(t *testing.T) {
	m := makeFinishedJobManagerWith4MiBJobs(maxRetainedJobs)

	runSumRes := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if got := m.RunningSummaries("", ""); got != nil {
				b.Fatalf("expected nil, got %d summaries", len(got))
			}
		}
	})
	if allocBytes := runSumRes.AllocedBytesPerOp(); allocBytes > 1024 {
		t.Fatalf("RunningSummaries allocated %d B/op with 32 finished 4 MiB jobs (limit 1024 B/op)", allocBytes)
	}

	listRes := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			got := m.List("", "")
			if len(got) != maxRetainedJobs {
				b.Fatalf("expected %d summaries, got %d", maxRetainedJobs, len(got))
			}
		}
	})
	if allocBytes := listRes.AllocedBytesPerOp(); allocBytes > 256*1024 {
		t.Fatalf("List allocated %d B/op with 32 finished 4 MiB jobs (limit 256 KiB/op)", allocBytes)
	}
}

func BenchmarkRunningSummaries(b *testing.B) {
	b.Run("0Jobs", func(b *testing.B) {
		m := newJobManager()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = m.RunningSummaries("", "")
		}
	})
	b.Run("32FinishedJobs4MiB", func(b *testing.B) {
		m := makeFinishedJobManagerWith4MiBJobs(maxRetainedJobs)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = m.RunningSummaries("", "")
		}
	})
}

func BenchmarkJobManagerList(b *testing.B) {
	b.Run("0Jobs", func(b *testing.B) {
		m := newJobManager()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = m.List("", "")
		}
	})
	b.Run("32FinishedJobs4MiB", func(b *testing.B) {
		m := makeFinishedJobManagerWith4MiBJobs(maxRetainedJobs)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = m.List("", "")
		}
	})
}

func BenchmarkRunCodeExecWithRetainedJobs(b *testing.B) {
	dir := b.TempDir()
	b.Run("0Jobs", func(b *testing.B) {
		prev := globalJobs
		globalJobs = newJobManager()
		defer func() { globalJobs = prev }()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd:  dir,
				Code: `1 + 1`,
			})
			if res.Error != "" {
				b.Fatalf("runCodeExec error: %s", res.Error)
			}
		}
	})
	b.Run("32FinishedJobs4MiB", func(b *testing.B) {
		prev := globalJobs
		globalJobs = makeFinishedJobManagerWith4MiBJobs(maxRetainedJobs)
		defer func() { globalJobs = prev }()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res := runCodeExec(ExecRequest{
				Cwd:  dir,
				Code: `1 + 1`,
			})
			if res.Error != "" {
				b.Fatalf("runCodeExec error: %s", res.Error)
			}
		}
	})
}

func BenchmarkHasRunningJobsContentionDuringSpawn(b *testing.B) {
	dir := b.TempDir()
	m := newJobManager()

	const numReaders = 7
	stopCh := make(chan struct{})
	samples := make([][]int64, numReaders)
	var readerWG sync.WaitGroup
	for r := range numReaders {
		readerWG.Add(1)
		go func(idx int) {
			defer readerWG.Done()
			local := make([]int64, 0, 1024)
			for {
				select {
				case <-stopCh:
					samples[idx] = local
					return
				default:
				}
				t0 := time.Now()
				_ = m.HasRunningJobs()
				local = append(local, time.Since(t0).Nanoseconds())
				time.Sleep(100 * time.Microsecond)
			}
		}(r)
	}

	sem := make(chan struct{}, maxConcurrentJobs)
	var reaperWG sync.WaitGroup
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sem <- struct{}{}
		job, err := m.Spawn("", dir, "true", "")
		if err != nil {
			<-sem
			close(stopCh)
			readerWG.Wait()
			reaperWG.Wait()
			b.Fatalf("spawn %d failed: %v", i, err)
		}
		reaperWG.Add(1)
		go func(j *bgJob) {
			defer reaperWG.Done()
			<-j.done
			<-sem
		}(job)
	}
	b.StopTimer()
	close(stopCh)
	readerWG.Wait()
	reaperWG.Wait()

	var all []int64
	for _, s := range samples {
		all = append(all, s...)
	}
	if len(all) > 0 {
		slices.Sort(all)
		pct := func(p float64) float64 {
			idx := int(float64(len(all)-1) * p)
			return float64(all[idx])
		}
		b.ReportMetric(pct(0.50), "p50-ns")
		b.ReportMetric(pct(0.95), "p95-ns")
		b.ReportMetric(pct(0.99), "p99-ns")
		b.ReportMetric(float64(all[len(all)-1]), "max-ns")
		b.ReportMetric(float64(len(all)), "samples")
	}
}

func BenchmarkSpawnParallelScaling(b *testing.B) {
	dir := b.TempDir()
	for _, workers := range []int{1, 4, 8} {
		b.Run(fmt.Sprintf("Workers%d", workers), func(b *testing.B) {
			m := newJobManager()
			b.StopTimer()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var wg sync.WaitGroup
				jobs := make([]*bgJob, workers)
				errs := make([]error, workers)
				start := make(chan struct{})
				for w := range workers {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						<-start
						jobs[idx], errs[idx] = m.Spawn("", dir, "true", "")
					}(w)
				}
				b.StartTimer()
				close(start)
				wg.Wait()
				b.StopTimer()
				for w, err := range errs {
					if err != nil {
						b.Fatalf("worker %d spawn failed: %v", w, err)
					}
					<-jobs[w].done
				}
			}
		})
	}
}

func TestJobManagerSpawnConcurrencyCap(t *testing.T) {
	m := newJobManager()
	dir := t.TempDir()

	const totalAttempts = maxConcurrentJobs * 3
	startCh := make(chan struct{})
	stopReaders := make(chan struct{})

	// Run concurrent readers while spawns race for slots to verify no races or nil derefs.
	var readerWG sync.WaitGroup
	for range 4 {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					_ = m.HasRunningJobs()
					_ = m.RunningSummaries("", dir)
					_ = m.List("", dir)
				}
			}
		}()
	}

	type result struct {
		job *bgJob
		err error
	}
	results := make([]result, totalAttempts)
	var spawnWG sync.WaitGroup
	for i := range totalAttempts {
		spawnWG.Add(1)
		go func(idx int) {
			defer spawnWG.Done()
			<-startCh
			job, err := m.Spawn("", dir, "sleep 10", "")
			results[idx] = result{job: job, err: err}
		}(i)
	}

	close(startCh)
	spawnWG.Wait()
	close(stopReaders)
	readerWG.Wait()

	var succeeded []*bgJob
	defer func() {
		for _, j := range succeeded {
			_, _ = m.Kill("", dir, j.id)
		}
	}()

	seenIDs := make(map[int]bool, maxConcurrentJobs)
	capErrors := 0
	for _, r := range results {
		if r.err == nil {
			if r.job == nil {
				t.Fatalf("expected non-nil job on nil error")
			}
			if seenIDs[r.job.id] {
				t.Fatalf("duplicate job id %d", r.job.id)
			}
			seenIDs[r.job.id] = true
			succeeded = append(succeeded, r.job)
		} else {
			if !strings.Contains(r.err.Error(), "background job cap reached") {
				t.Fatalf("unexpected spawn error: %v", r.err)
			}
			capErrors++
		}
	}

	if len(succeeded) != maxConcurrentJobs {
		t.Fatalf("expected exactly %d succeeded spawns, got %d (capErrors=%d)", maxConcurrentJobs, len(succeeded), capErrors)
	}
	if capErrors != totalAttempts-maxConcurrentJobs {
		t.Fatalf("expected %d cap errors, got %d", totalAttempts-maxConcurrentJobs, capErrors)
	}

	starting := m.starting.Load()
	m.mu.Lock()
	jobCount := len(m.jobs)
	m.mu.Unlock()
	if starting != 0 {
		t.Fatalf("expected m.starting == 0 after spawns settled, got %d", starting)
	}
	if jobCount != maxConcurrentJobs {
		t.Fatalf("expected %d jobs in map, got %d", maxConcurrentJobs, jobCount)
	}
	if !m.HasRunningJobs() {
		t.Fatalf("expected HasRunningJobs() == true while %d jobs are running", maxConcurrentJobs)
	}
	if running := m.RunningSummaries("", dir); len(running) != maxConcurrentJobs {
		t.Fatalf("expected %d RunningSummaries, got %d", maxConcurrentJobs, len(running))
	}

	for _, j := range succeeded {
		if _, err := m.Kill("", dir, j.id); err != nil {
			t.Fatalf("kill job %d: %v", j.id, err)
		}
	}
	if m.HasRunningJobs() {
		t.Fatalf("expected HasRunningJobs() == false after killing all jobs")
	}
}

func TestJobManagerSpawnStartFailureReleasesSlot(t *testing.T) {
	m := newJobManager()
	validDir := t.TempDir()
	missingDir := filepath.Join(validDir, "does-not-exist")

	// 1. Single failed Spawn releases m.starting and leaves m.jobs empty.
	job, err := m.Spawn("", missingDir, "true", "")
	if err == nil {
		_, _ = m.Kill("", missingDir, job.id)
		t.Fatalf("expected error for invalid cwd, got nil")
	}
	if !strings.Contains(err.Error(), "failed to start job:") {
		t.Fatalf("expected wrapped start error, got: %v", err)
	}

	starting := m.starting.Load()
	m.mu.Lock()
	jobCount := len(m.jobs)
	m.mu.Unlock()
	if starting != 0 {
		t.Fatalf("expected m.starting == 0 after failed start, got %d", starting)
	}
	if jobCount != 0 {
		t.Fatalf("expected empty m.jobs after failed start, got %d entries", jobCount)
	}
	if m.HasRunningJobs() {
		t.Fatalf("expected HasRunningJobs() == false after failed start")
	}
	if got := m.List("", missingDir); len(got) != 0 {
		t.Fatalf("expected empty List() after failed start, got %+v", got)
	}
	if got := m.RunningSummaries("", missingDir); got != nil {
		t.Fatalf("expected nil RunningSummaries() after failed start, got %+v", got)
	}

	// 2. When maxConcurrentJobs-1 jobs are running, a failed Spawn releases its reserved slot
	// so a subsequent valid Spawn succeeds.
	running := make([]*bgJob, 0, maxConcurrentJobs)
	defer func() {
		for _, j := range running {
			_, _ = m.Kill("", validDir, j.id)
		}
	}()
	for i := range maxConcurrentJobs - 1 {
		j, err := m.Spawn("", validDir, "sleep 10", "")
		if err != nil {
			t.Fatalf("spawn filler job %d: %v", i, err)
		}
		running = append(running, j)
	}

	if _, err := m.Spawn("", missingDir, "true", ""); err == nil {
		t.Fatalf("expected failed start for missingDir")
	}

	lastJob, err := m.Spawn("", validDir, "sleep 10", "")
	if err != nil {
		t.Fatalf("expected valid Spawn to succeed after failed start released slot, got: %v", err)
	}
	running = append(running, lastJob)

	starting = m.starting.Load()
	if starting != 0 {
		t.Fatalf("expected m.starting == 0, got %d", starting)
	}

	// 3. Direct check that HasRunningJobs returns true when m.starting > 0.
	m2 := newJobManager()
	m2.starting.Store(1)
	if !m2.HasRunningJobs() {
		t.Fatalf("expected HasRunningJobs() == true when m.starting > 0")
	}
	m2.starting.Store(0)
	if m2.HasRunningJobs() {
		t.Fatalf("expected HasRunningJobs() == false when m.starting == 0 and no jobs running")
	}
}

func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read pid file %s: %v", path, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid pid in %s: %q (%v)", path, string(data), err)
	}
	return pid
}

func TestRunShellCmdRawTimeoutKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()

	// Normal commands finishing before timeout preserve exit code and output.
	code, stdout, stderr, timedOut := runShellCmdRaw(context.Background(), dir, "printf 'ok-out\\n'; printf 'ok-err\\n' >&2; exit 7", "")
	if code != 7 || stdout != "ok-out\n" || stderr != "ok-err\n" || timedOut {
		t.Fatalf("unexpected normal command result: code=%d stdout=%q stderr=%q timedOut=%v", code, stdout, stderr, timedOut)
	}

	// Timed-out command with a forked child must kill the entire process group and return promptly.
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	t0 := time.Now()
	code, _, _, timedOut = runShellCmdRaw(ctx, dir, "sleep 10 & echo $! > child.pid; wait", "")
	elapsed := time.Since(t0)

	if !timedOut {
		t.Fatalf("expected timedOut=true, got false (code=%d, elapsed=%v)", code, elapsed)
	}
	if code == 0 {
		t.Fatalf("expected non-zero exit code on timeout, got 0")
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("expected runShellCmdRaw to return promptly after 300ms timeout, took %v", elapsed)
	}

	pid := readPIDFile(t, filepath.Join(dir, "child.pid"))
	waitForPIDDead(t, pid, 1*time.Second)
}

func TestRunShellCmdRawWaitDelayWithDetachedDescendant(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not available")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "detached.pid")
	t.Cleanup(func() {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
				killTestPIDAndGroup(pid)
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	t0 := time.Now()
	code, _, _, timedOut := runShellCmdRaw(ctx, dir, "setsid sleep 15 </dev/null & echo $! > detached.pid; wait", "")
	elapsed := time.Since(t0)

	if !timedOut {
		t.Fatalf("expected timedOut=true even when WaitDelay expires, got false (code=%d, elapsed=%v)", code, elapsed)
	}
	if code == 0 {
		t.Fatalf("expected non-zero code on timeout/WaitDelay, got 0")
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("expected WaitDelay to bound return time well below 15s, took %v", elapsed)
	}
}

func TestRunParallelCommandsTimeoutKillsProcessGroups(t *testing.T) {
	dir := t.TempDir()
	cmds := []string{
		"sleep 10 & echo $! > child0.pid; wait",
		"sleep 10 & echo $! > child1.pid; wait",
		"sleep 10 & echo $! > child2.pid; wait",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	t0 := time.Now()
	results := runParallelCommands(ctx, dir, cmds, "")
	elapsed := time.Since(t0)

	if elapsed >= 2*time.Second {
		t.Fatalf("expected runParallelCommands to return promptly after 300ms timeout, took %v", elapsed)
	}
	if len(results) != len(cmds) {
		t.Fatalf("expected %d results, got %d", len(cmds), len(results))
	}
	for i, r := range results {
		if !r.timedOut {
			t.Fatalf("result[%d]: expected timedOut=true, got false (code=%d)", i, r.code)
		}
		if r.code == 0 {
			t.Fatalf("result[%d]: expected non-zero code on timeout, got 0", i)
		}
		pid := readPIDFile(t, filepath.Join(dir, fmt.Sprintf("child%d.pid", i)))
		waitForPIDDead(t, pid, 1*time.Second)
	}
}

func TestStdioWorkerUnblocksAfterShellTimeout(t *testing.T) {
	tmp := t.TempDir()

	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	srvDone := make(chan error, 1)
	go func() {
		err := serveStdioWithWorkers(inR, outW, 1)
		_ = outW.Close()
		srvDone <- err
	}()

	req1 := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"timeoutMs":500,"code":"sh.run(\"sleep 4 & echo $! > child.pid; wait\")"}}}`+"\n", mustJSON(tmp))
	req2 := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%s,"code":"1 + 1"}}}`+"\n", mustJSON(tmp))

	t0 := time.Now()
	if _, err := inW.WriteString(req1 + req2); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()

	rawByID := make(map[string]string)
	scanner := bufio.NewScanner(outR)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		var resp rpcResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("invalid json response %q: %v", line, err)
		}
		rawByID[string(resp.ID)] = line
	}
	elapsed := time.Since(t0)
	_ = outR.Close()
	_ = inR.Close()
	if err := <-srvDone; err != nil {
		t.Fatalf("serveStdioWithWorkers error: %v", err)
	}

	if elapsed >= 2500*time.Millisecond {
		t.Fatalf("expected timed-out code_exec + queued code_read to finish in <2500ms, took %v", elapsed)
	}
	if len(rawByID) != 2 {
		t.Fatalf("expected 2 responses, got %d: %v", len(rawByID), rawByID)
	}
	if !strings.Contains(rawByID["1"], `"isError":true`) || !strings.Contains(strings.ToLower(rawByID["1"]), "timeout") {
		t.Fatalf("expected timeout error response for id=1, got: %s", rawByID["1"])
	}
	if strings.Contains(rawByID["2"], `"isError":true`) || !strings.Contains(rawByID["2"], "2") {
		t.Fatalf("expected successful code_read response for id=2, got: %s", rawByID["2"])
	}

	pid := readPIDFile(t, filepath.Join(tmp, "child.pid"))
	waitForPIDDead(t, pid, 1*time.Second)
}

func TestJobManagerListCachesFinishedSummaryAndTracksLiveJobs(t *testing.T) {
	m := newJobManager()
	now := time.Now()

	// 1. Register a finished job and verify repeated List() calls return identical summaries and cache it.
	doneCh := make(chan struct{})
	close(doneCh)
	finishedJob := &bgJob{
		id:        1,
		cmd:       "echo done",
		startedAt: now.Add(-2 * time.Second),
		doneAt:    now.Add(-1 * time.Second),
		done:      doneCh,
		stdout:    makeCappedBuf("line1\nline2\n"),
		stderr:    makeCappedBuf("err1\n"),
		running:   false,
		code:      0,
	}
	m.mu.Lock()
	m.registerJobLocked(finishedJob)
	m.mu.Unlock()

	// 2. Register a live running job whose output will grow between List() calls.
	liveJob := &bgJob{
		id:        2,
		cmd:       "live-worker",
		startedAt: now.Add(-500 * time.Millisecond),
		done:      make(chan struct{}),
		stdout:    makeCappedBuf("step1\n"),
		stderr:    makeCappedBuf(""),
		running:   true,
	}
	m.mu.Lock()
	m.registerJobLocked(liveJob)
	m.mu.Unlock()

	if !m.HasRunningJobs() {
		t.Fatalf("expected HasRunningJobs() == true while live job is running")
	}

	firstList := m.List("", "")
	if len(firstList) != 2 {
		t.Fatalf("expected 2 jobs in List(), got %d", len(firstList))
	}
	if firstList[0].ID != 1 || firstList[0].Running || firstList[0].Tail != referenceJobTail("line1\nline2\n", "err1\n") {
		t.Fatalf("unexpected finished job summary on first List(): %+v", firstList[0])
	}
	if firstList[1].ID != 2 || !firstList[1].Running || firstList[1].Tail != "step1" {
		t.Fatalf("unexpected live job summary on first List(): %+v", firstList[1])
	}

	finishedJob.mu.Lock()
	finCached := finishedJob.finalSummaryCached
	finishedJob.mu.Unlock()
	if !finCached {
		t.Fatalf("expected finished job summary to be cached after List()")
	}
	liveJob.mu.Lock()
	liveCached := liveJob.finalSummaryCached
	liveJob.mu.Unlock()
	if liveCached {
		t.Fatalf("expected live running job summary not to be cached")
	}

	// Append output to live job and verify List() reflects the new output while finished job stays identical.
	_, _ = liveJob.stdout.Write([]byte("step2\n"))
	secondList := m.List("", "")
	if secondList[0] != firstList[0] {
		t.Fatalf("expected identical cached summary for finished job:\nfirst:  %+v\nsecond: %+v", firstList[0], secondList[0])
	}
	if secondList[1].Tail != "step1\nstep2" || secondList[1].Bytes != len("step1\nstep2\n") {
		t.Fatalf("expected updated live job summary, got %+v", secondList[1])
	}

	// Mark live job finished, call List() twice, and verify caching and identical output.
	m.markJobFinished(liveJob, 0, time.Now())
	close(liveJob.done)
	if m.HasRunningJobs() {
		t.Fatalf("expected HasRunningJobs() == false after live job finished")
	}
	if got := m.RunningSummaries("", ""); got != nil {
		t.Fatalf("expected nil RunningSummaries() after live job finished, got %+v", got)
	}

	thirdList := m.List("", "")
	fourthList := m.List("", "")
	if thirdList[1] != fourthList[1] {
		t.Fatalf("expected identical cached summary after live job finished:\nthird:  %+v\nfourth: %+v", thirdList[1], fourthList[1])
	}
	if thirdList[1].Running || thirdList[1].Tail != "step1\nstep2" {
		t.Fatalf("unexpected final summary for completed job: %+v", thirdList[1])
	}

	// 3. Verify Remove on a running job followed by markJobFinished does not underflow runningCount.
	removedJob := &bgJob{
		id:        3,
		cmd:       "removed-while-running",
		startedAt: time.Now(),
		done:      make(chan struct{}),
		stdout:    makeCappedBuf(""),
		stderr:    makeCappedBuf(""),
		running:   true,
	}
	m.mu.Lock()
	m.registerJobLocked(removedJob)
	m.mu.Unlock()
	if !m.HasRunningJobs() {
		t.Fatalf("expected HasRunningJobs() == true after registering running job")
	}
	m.Remove(removedJob.id)
	m.markJobFinished(removedJob, 0, time.Now())
	if got := m.runningCount.Load(); got != 0 {
		t.Fatalf("expected runningCount == 0 after Remove + markJobFinished, got %d", got)
	}
	if m.HasRunningJobs() {
		t.Fatalf("expected HasRunningJobs() == false after Remove")
	}
}

func referenceDistillCheckOutput(code int, stdout, stderr string, timedOut bool, filterRe *regexp.Regexp, maxMatches, tailLines, contextLines int) checkResult {
	combined := stdout
	if stderr != "" {
		if combined != "" && !strings.HasSuffix(combined, "\n") {
			combined += "\n"
		}
		combined += stderr
	}
	allLines := strings.Split(strings.TrimRight(combined, "\n"), "\n")
	if len(allLines) == 1 && allLines[0] == "" {
		allLines = nil
	}
	matches := make([]string, 0, 16)
	matchCount := 0
	captured := make(map[int]bool)
	nonEmpty := make([]string, 0, len(allLines))
	for idx, l := range allLines {
		if strings.TrimSpace(l) != "" {
			nonEmpty = append(nonEmpty, l)
		}
		if filterRe.MatchString(l) {
			matchCount++
			if len(matches) < maxMatches && !captured[idx] {
				matches = append(matches, l)
				captured[idx] = true
			}
			added := 0
			for j := idx + 1; j < len(allLines) && added < contextLines && len(matches) < maxMatches; j++ {
				if strings.TrimSpace(allLines[j]) == "" {
					continue
				}
				if !captured[j] {
					matches = append(matches, allLines[j])
					captured[j] = true
					added++
				}
			}
		}
	}
	var tail []string
	if tailLines > 0 && len(nonEmpty) > 0 {
		startTail := max(len(nonEmpty)-tailLines, 0)
		tail = nonEmpty[startTail:]
	}
	ok := code == 0 && !timedOut
	outId := ""
	if len(combined) > 0 && (!ok || len(combined) > 2048) {
		outId = "cached"
	}
	return checkResult{
		OK:         ok,
		Code:       code,
		TimedOut:   timedOut,
		TotalLines: len(allLines),
		MatchCount: matchCount,
		Matches:    matches,
		Tail:       tail,
		OutputId:   outId,
		Bytes:      len(combined),
	}
}

func assertCheckResultEqual(t *testing.T, label string, got, want checkResult) {
	t.Helper()
	if got.OK != want.OK || got.Code != want.Code || got.TimedOut != want.TimedOut ||
		got.TotalLines != want.TotalLines || got.MatchCount != want.MatchCount ||
		got.Bytes != want.Bytes {
		t.Fatalf("%s: scalar mismatch:\n got: %+v\nwant: %+v", label, got, want)
	}
	if (got.OutputId != "") != (want.OutputId != "") {
		t.Fatalf("%s: OutputId presence mismatch: got=%q want=%q", label, got.OutputId, want.OutputId)
	}
	if (got.Matches == nil) != (want.Matches == nil) {
		t.Fatalf("%s: Matches nilness mismatch: got=%#v want=%#v", label, got.Matches, want.Matches)
	}
	if !slices.Equal(got.Matches, want.Matches) {
		t.Fatalf("%s: Matches mismatch:\n got: %#v\nwant: %#v", label, got.Matches, want.Matches)
	}
	if (got.Tail == nil) != (want.Tail == nil) {
		t.Fatalf("%s: Tail nilness mismatch: got=%#v want=%#v", label, got.Tail, want.Tail)
	}
	if !slices.Equal(got.Tail, want.Tail) {
		t.Fatalf("%s: Tail mismatch:\n got: %#v\nwant: %#v", label, got.Tail, want.Tail)
	}
}

func TestDistillCheckOutputEquivalence(t *testing.T) {
	customRe := regexp.MustCompile(`WARN:[0-9]+`)
	cases := []struct {
		name         string
		code         int
		stdout       string
		stderr       string
		timedOut     bool
		filterRe     *regexp.Regexp
		maxMatches   int
		tailLines    int
		contextLines int
	}{
		{
			name:         "empty output",
			code:         0,
			stdout:       "",
			stderr:       "",
			filterRe:     defaultCheckFailRe,
			maxMatches:   50,
			tailLines:    15,
			contextLines: 3,
		},
		{
			name:         "only newlines",
			code:         1,
			stdout:       "\n\n\n",
			stderr:       "",
			filterRe:     defaultCheckFailRe,
			maxMatches:   50,
			tailLines:    15,
			contextLines: 3,
		},
		{
			name:         "only whitespace lines",
			code:         0,
			stdout:       "   \n\t\n\u00a0\n",
			stderr:       "",
			filterRe:     defaultCheckFailRe,
			maxMatches:   50,
			tailLines:    15,
			contextLines: 3,
		},
		{
			name:         "leading newline and single line",
			code:         0,
			stdout:       "\nhello world\n",
			stderr:       "",
			filterRe:     defaultCheckFailRe,
			maxMatches:   50,
			tailLines:    15,
			contextLines: 3,
		},
		{
			name:         "stdout without trailing newline plus stderr",
			code:         1,
			stdout:       "step 1\nstep 2",
			stderr:       "ERROR: boom\nstack 1\nstack 2\nstack 3\nstack 4\n",
			filterRe:     defaultCheckFailRe,
			maxMatches:   50,
			tailLines:    3,
			contextLines: 2,
		},
		{
			name:         "overlapping consecutive matches",
			code:         1,
			stdout:       "ok 1\nFAIL 1\nFAIL 2\nctx A\nctx B\nctx C\nctx D\nok 2\n",
			stderr:       "",
			filterRe:     defaultCheckFailRe,
			maxMatches:   50,
			tailLines:    5,
			contextLines: 2,
		},
		{
			name:         "three overlapping consecutive matches",
			code:         1,
			stdout:       "FAIL 1\nFAIL 2\nFAIL 3\nc1\nc2\nc3\nc4\nc5\nc6\nc7\n",
			stderr:       "",
			filterRe:     defaultCheckFailRe,
			maxMatches:   50,
			tailLines:    4,
			contextLines: 2,
		},
		{
			name:         "overlapping matches with blank lines in context",
			code:         1,
			stdout:       "FAIL 1\n\n   \nc1\nFAIL 2\n\nc2\nc3\nc4\nc5\n",
			stderr:       "",
			filterRe:     defaultCheckFailRe,
			maxMatches:   50,
			tailLines:    4,
			contextLines: 2,
		},
		{
			name:         "maxMatches cap preserves matchCount",
			code:         1,
			stdout:       "FAIL 1\nc1\nc2\nFAIL 2\nc3\nFAIL 3\nFAIL 4\n",
			stderr:       "",
			filterRe:     defaultCheckFailRe,
			maxMatches:   3,
			tailLines:    2,
			contextLines: 2,
		},
		{
			name:         "maxMatches zero still counts matches",
			code:         1,
			stdout:       "FAIL 1\nERROR 2\nok\n",
			stderr:       "",
			filterRe:     defaultCheckFailRe,
			maxMatches:   0,
			tailLines:    2,
			contextLines: 2,
		},
		{
			name:         "tailLines zero yields nil tail",
			code:         0,
			stdout:       "a\nb\nc\n",
			stderr:       "",
			filterRe:     defaultCheckFailRe,
			maxMatches:   50,
			tailLines:    0,
			contextLines: 3,
		},
		{
			name:         "tailLines exact multiple of nonEmpty count",
			code:         0,
			stdout:       "1\n2\n3\n4\n5\n6\n",
			stderr:       "",
			filterRe:     defaultCheckFailRe,
			maxMatches:   50,
			tailLines:    3,
			contextLines: 0,
		},
		{
			name:         "tailLines larger than nonEmpty count",
			code:         0,
			stdout:       "1\n\n2\n",
			stderr:       "",
			filterRe:     defaultCheckFailRe,
			maxMatches:   50,
			tailLines:    10,
			contextLines: 0,
		},
		{
			name:         "all default tokens and unicode symbols",
			code:         1,
			stdout:       "--- FAIL: TestA\nTypeError: x\nERR! npm\nerr_assertion\nException in thread\npanic: nil\nfatal: bad\nnot ok 1\n✗ test 1\n✘ test 2\n✖ test 3\nnot o\u212a 2\nerr_a\u017f\u017fertion\n✓ passed\n",
			stderr:       "",
			filterRe:     defaultCheckFailRe,
			maxMatches:   50,
			tailLines:    5,
			contextLines: 0,
		},
		{
			name:         "custom regex filter",
			code:         0,
			stdout:       "ok\nFAIL ignored by custom\nWARN:42 something\ndetail 1\ndetail 2\nWARN:99 next\ndetail 3\n",
			stderr:       "",
			filterRe:     customRe,
			maxMatches:   50,
			tailLines:    4,
			contextLines: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := distillCheckOutputScoped("", "", tc.code, tc.stdout, tc.stderr, tc.timedOut, tc.filterRe, tc.maxMatches, tc.tailLines, tc.contextLines)
			want := referenceDistillCheckOutput(tc.code, tc.stdout, tc.stderr, tc.timedOut, tc.filterRe, tc.maxMatches, tc.tailLines, tc.contextLines)
			assertCheckResultEqual(t, tc.name, got, want)
		})
	}

	// Randomized equivalence fuzzing across diverse lines and parameters.
	rng := rand.New(rand.NewSource(12345))
	linePool := []string{
		"",
		"   ",
		"\t",
		"=== RUN   TestSomething",
		"--- PASS: TestSomething (0.01s)",
		"ok  \tpkg/foo\t0.123s",
		"--- FAIL: TestBroken (0.02s)",
		"    foo_test.go:42: Error: expected 1, got 2",
		"ERR! code ELIFECYCLE",
		"ERR_ASSERTION: boom",
		"NullPointerException at line 10",
		"panic: runtime error",
		"fatal: not a git repository",
		"not ok 3 - should work",
		"✗ failed test",
		"✘ failed test",
		"✖ failed test",
		"✓ passed test with unicode é",
		"not o\u212a 4 - kelvin sign",
		"err_a\u017f\u017fertion - long s",
		"WARN:123 custom warning",
		"regular non-matching line with panic and fatal without colon",
	}
	for i := range 200 {
		nOut := rng.Intn(40)
		var sbOut, sbErr strings.Builder
		for range nOut {
			sbOut.WriteString(linePool[rng.Intn(len(linePool))])
			sbOut.WriteByte('\n')
		}
		nErr := rng.Intn(10)
		for range nErr {
			sbErr.WriteString(linePool[rng.Intn(len(linePool))])
			sbErr.WriteByte('\n')
		}
		filter := defaultCheckFailRe
		if i%5 == 0 {
			filter = customRe
		}
		maxM := []int{0, 1, 3, 10, 50}[rng.Intn(5)]
		tailL := []int{0, 1, 3, 7, 15}[rng.Intn(5)]
		ctxL := []int{0, 1, 2, 3}[rng.Intn(4)]
		code := rng.Intn(2)
		got := distillCheckOutputScoped("", "", code, sbOut.String(), sbErr.String(), false, filter, maxM, tailL, ctxL)
		want := referenceDistillCheckOutput(code, sbOut.String(), sbErr.String(), false, filter, maxM, tailL, ctxL)
		assertCheckResultEqual(t, fmt.Sprintf("fuzz-%d", i), got, want)
	}
}

func makeDistillBenchOutput(lines int, withMatches bool) string {
	var sb strings.Builder
	sb.Grow(lines * 48)
	for i := range lines {
		if withMatches && i%500 == 250 {
			fmt.Fprintf(&sb, "--- FAIL: TestSuiteCase%05d (0.01s)\n", i)
		} else {
			fmt.Fprintf(&sb, "--- PASS: TestSuiteCase%05d (0.00s)\n", i)
		}
	}
	return sb.String()
}

func TestMatchDefaultCheckFailEquivalence(t *testing.T) {
	lines := []string{
		"",
		"   ",
		"--- PASS: TestFoo (0.00s)",
		"ok  \tcode-mode-mcp\t0.123s",
		"FAIL",
		"fail",
		"FaIlEd to build",
		"--- FAIL: TestBar",
		"ERROR",
		"error",
		"AssertionError: expected true",
		"ReferenceError: x is not defined",
		"TypeError: cannot read property",
		"SyntaxError: unexpected token",
		"ERR!",
		"err! npm failure",
		"ERR_ASSERTION",
		"err_assertion",
		"Exception",
		"NullPointerException",
		"panic:",
		"PANIC: runtime error",
		"fatal:",
		"FATAL: repository not found",
		"not ok",
		"NOT OK 1 - test",
		"✗",
		"✘",
		"✖",
		"  ✗ test failed",
		"  ✘ test failed",
		"  ✖ test failed",
		"✓ passed",
		"✓ passed with FAIL",
		"✓ passed with unicode é and no error token",
		"not o\u212a 1",           // Unicode Kelvin sign folds to 'k'
		"err_a\u017f\u017fertion", // Unicode long s folds to 's'
		"panic without colon",
		"fatal without colon",
		"err without bang or or",
		"err_assert",
		"not_ok",
		"not\tok",
		"except",
		"f",
		"fa",
		"fai",
		"e",
		"er",
		"err",
		"p",
		"n",
		"\xe2\x9c",     // truncated UTF-8 prefix of cross symbols
		"\xe2\x9c\x95", // ✕ (U+2715) not in defaultCheckFailRe
		"\xe2\x9c\x99", // ✙ (U+2719) not in defaultCheckFailRe
	}
	for _, line := range lines {
		got := matchDefaultCheckFail(line)
		want := defaultCheckFailRe.MatchString(line)
		if got != want {
			t.Errorf("matchDefaultCheckFail(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestDistillCheckOutputAllocations(t *testing.T) {
	out := makeDistillBenchOutput(10000, false)
	// Warm up globalOutputCache so steady-state allocations reflect only per-call work.
	_ = distillCheckOutputScoped("", "", 0, out, "", false, defaultCheckFailRe, 50, 15, 3)

	const runs = 20
	allocs := testing.AllocsPerRun(runs, func() {
		res := distillCheckOutputScoped("", "", 0, out, "", false, defaultCheckFailRe, 50, 15, 3)
		if res.TotalLines != 10000 || len(res.Tail) != 15 || res.MatchCount != 0 {
			t.Fatalf("unexpected result: total=%d tail=%d matches=%d", res.TotalLines, len(res.Tail), res.MatchCount)
		}
	})
	if allocs > 10 {
		t.Fatalf("expected O(1) allocations for streaming distillCheckOutputScoped on 10k lines, got %.1f allocs/run", allocs)
	}

	var m1, m2 runtime.MemStats
	runtime.ReadMemStats(&m1)
	for range runs {
		_ = distillCheckOutputScoped("", "", 0, out, "", false, defaultCheckFailRe, 50, 15, 3)
	}
	runtime.ReadMemStats(&m2)
	bytesPerRun := (m2.TotalAlloc - m1.TotalAlloc) / runs
	if bytesPerRun > 4096 {
		t.Fatalf("expected O(tailLines) bytes allocated for 10k lines, got %d B/run (want <= 4096)", bytesPerRun)
	}
}

func BenchmarkDistillCheckOutput_1kLines(b *testing.B) {
	out := makeDistillBenchOutput(1000, false)
	b.SetBytes(int64(len(out)))
	b.ResetTimer()
	for range b.N {
		_ = distillCheckOutputScoped("", "", 0, out, "", false, defaultCheckFailRe, 50, 15, 3)
	}
}

func BenchmarkDistillCheckOutput_10kLines(b *testing.B) {
	out := makeDistillBenchOutput(10000, false)
	b.SetBytes(int64(len(out)))
	b.ResetTimer()
	for range b.N {
		_ = distillCheckOutputScoped("", "", 0, out, "", false, defaultCheckFailRe, 50, 15, 3)
	}
}

func BenchmarkDistillCheckOutput_50kLines(b *testing.B) {
	out := makeDistillBenchOutput(50000, false)
	b.SetBytes(int64(len(out)))
	b.ResetTimer()
	for range b.N {
		_ = distillCheckOutputScoped("", "", 0, out, "", false, defaultCheckFailRe, 50, 15, 3)
	}
}

func BenchmarkDistillCheckOutput_10kLinesWithMatches(b *testing.B) {
	out := makeDistillBenchOutput(10000, true)
	b.SetBytes(int64(len(out)))
	b.ResetTimer()
	for range b.N {
		_ = distillCheckOutputScoped("", "", 1, out, "", false, defaultCheckFailRe, 50, 15, 3)
	}
}

func TestShellResultJSONNull(t *testing.T) {
	dir := t.TempDir()
	allowShell := true
	res := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Code: `
var rNull = sh.run("printf 'null'");
var v = rNull.json();
var rNested = sh.run('printf \'{"a":null,"b":[null,2]}\'');
var nested = rNested.json();
var badErr = "";
try {
  sh.run("printf '{bad'").json();
} catch (e) {
  badErr = String(e);
}
JSON.stringify({
  isNull: v === null,
  isUndef: v === undefined,
  nestedNull: nested.a === null && nested.b[0] === null && nested.b[1] === 2,
  badErrOk: badErr.indexOf("shell result .json() parse error") !== -1
});
`,
	})
	if res.Error != "" {
		t.Fatalf("shell result .json() test failed: %s", res.Error)
	}
	want := `{"isNull":true,"isUndef":false,"nestedNull":true,"badErrOk":true}`
	if res.Result != want {
		t.Fatalf("got %#v, want %s", res.Result, want)
	}
}

func TestShellResultJSONProtoOwnProperty(t *testing.T) {
	dir := t.TempDir()
	allowShell := true
	res := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Code: `
var obj = sh.run('printf \'{"__proto__":{"injected":123},"ok":true}\'').json();
JSON.stringify({
  sameProto: Object.getPrototypeOf(obj) === Object.prototype,
  ownProto: Object.prototype.hasOwnProperty.call(obj, "__proto__"),
  injectedUndef: obj.injected === undefined,
  nestedInjected: obj["__proto__"].injected,
  ok: obj.ok
});
`,
	})
	if res.Error != "" {
		t.Fatalf("shell result .json() __proto__ test failed: %s", res.Error)
	}
	want := `{"sameProto":true,"ownProto":true,"injectedUndef":true,"nestedInjected":123,"ok":true}`
	if res.Result != want {
		t.Fatalf("got %#v, want %s", res.Result, want)
	}
}

func TestShCheckNonEnumerableStreams(t *testing.T) {
	dir := t.TempDir()
	allowShell := true

	// 1. sh.check with stdout and stderr exposes readable non-enumerable streams without polluting keys/JSON/spread.
	res := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Code: `
var r = sh.check("printf 'out1\\nout2\\n'; printf 'err1\\n' >&2; exit 2");
var { stdout, stderr, output } = r;
var keys = Object.keys(r);
var jsonObj = JSON.parse(JSON.stringify(r));
var spreadObj = { ...r };
var empty = sh.check("true");
({
	directOut: r.stdout,
	directErr: r.stderr,
	directOutput: r.output,
	directOutputAgain: r.output,
	destructOut: stdout,
	destructErr: stderr,
	destructOutput: output,
	keysHasStreams: keys.includes("stdout") || keys.includes("stderr") || keys.includes("output"),
	jsonHasStreams: ("stdout" in jsonObj) || ("stderr" in jsonObj) || ("output" in jsonObj),
	spreadHasStreams: ("stdout" in spreadObj) || ("stderr" in spreadObj) || ("output" in spreadObj),
	emptyTailIsArray: Array.isArray(empty.tail),
	emptyStreamsOk: empty.stdout === "" && empty.stderr === "" && empty.output === "",
	emptyTailLen: empty.tail.length
});
`,
	})
	if res.Error != "" {
		t.Fatalf("sh.check non-enumerable streams test failed: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	wantOut := "out1\nout2\n"
	wantErr := "err1\n"
	wantCombined := "out1\nout2\n[stderr]\nerr1\n"
	if m["directOut"] != wantOut || m["destructOut"] != wantOut {
		t.Fatalf("stdout mismatch: direct=%q destruct=%q want=%q", m["directOut"], m["destructOut"], wantOut)
	}
	if m["directErr"] != wantErr || m["destructErr"] != wantErr {
		t.Fatalf("stderr mismatch: direct=%q destruct=%q want=%q", m["directErr"], m["destructErr"], wantErr)
	}
	if m["directOutput"] != wantCombined || m["directOutputAgain"] != wantCombined || m["destructOutput"] != wantCombined {
		t.Fatalf("output mismatch: direct=%q again=%q destruct=%q want=%q", m["directOutput"], m["directOutputAgain"], m["destructOutput"], wantCombined)
	}
	if m["keysHasStreams"] != false || m["jsonHasStreams"] != false || m["spreadHasStreams"] != false {
		t.Fatalf("streams leaked into enumerable view: %#v", m)
	}
	if m["emptyTailIsArray"] != true || m["emptyStreamsOk"] != true || m["emptyTailLen"] != int64(0) {
		t.Fatalf("unexpected empty sh.check result: %#v", m)
	}

	// 2. Direct return of sh.check (even >2KB output) exports zero stream keys.
	resBig := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Code:       `sh.check("printf '%02500d\\n' 0; printf 'warn\\n' >&2");`,
	})
	if resBig.Error != "" {
		t.Fatalf("direct big sh.check failed: %s", resBig.Error)
	}
	bigMap, ok := resBig.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any from sh.check, got %T", resBig.Result)
	}
	for _, forbidden := range []string{"stdout", "stderr", "output"} {
		if _, exists := bigMap[forbidden]; exists {
			t.Fatalf("direct sh.check export leaked key %q: %#v", forbidden, bigMap)
		}
	}
	if outID, _ := bigMap["outputId"].(string); outID == "" {
		t.Fatalf("expected outputId on >2KB sh.check result, got %#v", bigMap)
	}

	// 3. Detached sh.check exposes non-enumerable empty streams and omits them from Export().
	resDet := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Code: `
var d = sh.check("sleep 3", { detachAfterMs: 50 });
var dKeys = Object.keys(d);
var streamsOk = d.stdout === "" && d.stderr === "" && d.output === "";
var leaked = dKeys.includes("stdout") || dKeys.includes("stderr") || dKeys.includes("output");
var killed = sh.kill(d.jobId);
({ detached: d.detached, running: d.running, streamsOk: streamsOk, leaked: leaked, killed: killed.killed, raw: d });
`,
	})
	if resDet.Error != "" {
		t.Fatalf("detached sh.check failed: %s", resDet.Error)
	}
	dm := resDet.Result.(map[string]any)
	if dm["detached"] != true || dm["running"] != true || dm["streamsOk"] != true || dm["leaked"] != false {
		t.Fatalf("unexpected detached sh.check assertions: %#v", dm)
	}
	rawDet := dm["raw"].(map[string]any)
	for _, forbidden := range []string{"stdout", "stderr", "output"} {
		if _, exists := rawDet[forbidden]; exists {
			t.Fatalf("detached sh.check export leaked key %q: %#v", forbidden, rawDet)
		}
	}

	// 4. sh.checkAll returns a real JS Array whose items have non-enumerable streams and export cleanly.
	resAll := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Code: `
var ca = sh.checkAll(["printf 'a_out\\n'", "printf 'b_out\\n'; printf 'b_err\\n' >&2; exit 3"]);
({
	isArray: Array.isArray(ca.results),
	r0Out: ca.results[0].stdout,
	r0Err: ca.results[0].stderr,
	r0Output: ca.results[0].output,
	r1Out: ca.results[1].stdout,
	r1Err: ca.results[1].stderr,
	r1Output: ca.results[1].output,
	anyKeyLeak: ca.results.some(function(r) {
		var ks = Object.keys(r);
		return ks.includes("stdout") || ks.includes("stderr") || ks.includes("output");
	}),
	ca: ca
});
`,
	})
	if resAll.Error != "" {
		t.Fatalf("sh.checkAll non-enumerable streams failed: %s", resAll.Error)
	}
	am := resAll.Result.(map[string]any)
	if am["isArray"] != true || am["anyKeyLeak"] != false {
		t.Fatalf("unexpected sh.checkAll array/keys state: %#v", am)
	}
	if am["r0Out"] != "a_out\n" || am["r0Err"] != "" || am["r0Output"] != "a_out\n" {
		t.Fatalf("unexpected sh.checkAll item 0 streams: %#v", am)
	}
	if am["r1Out"] != "b_out\n" || am["r1Err"] != "b_err\n" || am["r1Output"] != "b_out\n[stderr]\nb_err\n" {
		t.Fatalf("unexpected sh.checkAll item 1 streams: %#v", am)
	}
	caExport := am["ca"].(map[string]any)
	caResults, ok := caExport["results"].([]any)
	if !ok || len(caResults) != 2 {
		t.Fatalf("expected []any of len 2 in exported sh.checkAll results, got %T %#v", caExport["results"], caExport["results"])
	}
	for i, item := range caResults {
		im, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("expected map[string]any for sh.checkAll results[%d], got %T", i, item)
		}
		for _, forbidden := range []string{"stdout", "stderr", "output"} {
			if _, exists := im[forbidden]; exists {
				t.Fatalf("sh.checkAll results[%d] export leaked key %q: %#v", i, forbidden, im)
			}
		}
	}
}

func TestShellResultLazyNonEnumerableOutputAndInlineBudget(t *testing.T) {
	dir := t.TempDir()
	allowShell := true

	// 1. sh.run, sh.$, sh.parallel, and sh.wait keep stdout/stderr enumerable and expose output/out as lazy non-enumerable getters.
	res := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Code: `
var r = sh.run("printf 'run1\\nrun2\\n'; printf 'rerr\\n' >&2");
var tCmd = sh.$("printf '{\"k\":42}\\n'");
var p = sh.parallel([
	"printf 'p1\\n'; printf 'pe1\\n' >&2",
	"printf '{\"ok\":true}\\n'"
]);
var j = sh.spawn("printf 'w1\\nw2\\n'; printf 'werr\\n' >&2");
var w = sh.wait(j.jobId, 3000);

function inspect(obj) {
	var { output, out } = obj;
	var keys = Object.keys(obj);
	var jsonObj = JSON.parse(JSON.stringify(obj));
	var spreadObj = { ...obj };
	var descOutput = Object.getOwnPropertyDescriptor(obj, "output");
	var descOut = Object.getOwnPropertyDescriptor(obj, "out");
	return {
		stdout: obj.stdout,
		stderr: obj.stderr,
		directOutput: obj.output,
		directOutputAgain: obj.output,
		directOut: obj.out,
		destructOutput: output,
		destructOut: out,
		keysHasStdout: keys.includes("stdout"),
		keysHasStderr: keys.includes("stderr"),
		keysHasOutput: keys.includes("output"),
		keysHasOut: keys.includes("out"),
		jsonHasStdout: "stdout" in jsonObj,
		jsonHasStderr: "stderr" in jsonObj,
		jsonHasOutput: "output" in jsonObj,
		jsonHasOut: "out" in jsonObj,
		spreadHasStdout: "stdout" in spreadObj,
		spreadHasStderr: "stderr" in spreadObj,
		spreadHasOutput: "output" in spreadObj,
		spreadHasOut: "out" in spreadObj,
		outputIsGetter: typeof (descOutput && descOutput.get) === "function" && descOutput.enumerable === false,
		outIsGetter: typeof (descOut && descOut.get) === "function" && descOut.enumerable === false
	};
}

({
	run: inspect(r),
	dollar: inspect(tCmd),
	par0: inspect(p[0]),
	par1: inspect(p[1]),
	wait: inspect(w),
	runText: r.text(),
	runLines: r.lines(),
	dollarJson: tCmd.json(),
	par1Json: p[1].json(),
	rawRun: r,
	rawPar: p,
	rawWait: w
});
`,
	})
	if res.Error != "" {
		t.Fatalf("lazy non-enumerable shell output test failed: %s", res.Error)
	}
	m := res.Result.(map[string]any)

	checkInspected := func(label string, wantOut, wantErr, wantCombined string) {
		t.Helper()
		im := m[label].(map[string]any)
		if im["stdout"] != wantOut || im["stderr"] != wantErr {
			t.Fatalf("%s streams mismatch: got stdout=%q stderr=%q, want %q / %q", label, im["stdout"], im["stderr"], wantOut, wantErr)
		}
		if im["directOutput"] != wantCombined || im["directOutputAgain"] != wantCombined || im["directOut"] != wantCombined || im["destructOutput"] != wantCombined || im["destructOut"] != wantCombined {
			t.Fatalf("%s output/out mismatch: %#v (want %q)", label, im, wantCombined)
		}
		if im["keysHasStdout"] != true || im["keysHasStderr"] != true || im["jsonHasStdout"] != true || im["jsonHasStderr"] != true || im["spreadHasStdout"] != true || im["spreadHasStderr"] != true {
			t.Fatalf("%s missing enumerable stdout/stderr: %#v", label, im)
		}
		if im["keysHasOutput"] != false || im["keysHasOut"] != false || im["jsonHasOutput"] != false || im["jsonHasOut"] != false || im["spreadHasOutput"] != false || im["spreadHasOut"] != false {
			t.Fatalf("%s leaked output/out into enumerable view: %#v", label, im)
		}
		if im["outputIsGetter"] != true || im["outIsGetter"] != true {
			t.Fatalf("%s output/out must be non-enumerable getters: %#v", label, im)
		}
	}
	checkInspected("run", "run1\nrun2\n", "rerr\n", "run1\nrun2\n[stderr]\nrerr\n")
	checkInspected("dollar", "{\"k\":42}\n", "", "{\"k\":42}\n")
	checkInspected("par0", "p1\n", "pe1\n", "p1\n[stderr]\npe1\n")
	checkInspected("par1", "{\"ok\":true}\n", "", "{\"ok\":true}\n")
	checkInspected("wait", "w1\nw2\n", "werr\n", "w1\nw2\n[stderr]\nwerr\n")

	if m["runText"] != "run1\nrun2\n" {
		t.Fatalf("sh.run .text() mismatch: %#v", m["runText"])
	}
	if dj := m["dollarJson"].(map[string]any); dj["k"] != int64(42) {
		t.Fatalf("sh.$ .json() mismatch: %#v", dj)
	}
	if pj := m["par1Json"].(map[string]any); pj["ok"] != true {
		t.Fatalf("sh.parallel[1] .json() mismatch: %#v", pj)
	}

	rawRun := m["rawRun"].(map[string]any)
	for _, forbidden := range []string{"output", "out"} {
		if _, exists := rawRun[forbidden]; exists {
			t.Fatalf("exported sh.run leaked key %q: %#v", forbidden, rawRun)
		}
	}
	rawWait := m["rawWait"].(map[string]any)
	for _, forbidden := range []string{"output", "out"} {
		if _, exists := rawWait[forbidden]; exists {
			t.Fatalf("exported sh.wait leaked key %q: %#v", forbidden, rawWait)
		}
	}
	parJSON, err := json.Marshal(m["rawPar"])
	if err != nil {
		t.Fatalf("marshal exported sh.parallel: %v", err)
	}
	var parItems []map[string]any
	if err := json.Unmarshal(parJSON, &parItems); err != nil {
		t.Fatalf("unmarshal exported sh.parallel: %v", err)
	}
	for i, im := range parItems {
		for _, forbidden := range []string{"output", "out"} {
			if _, exists := im[forbidden]; exists {
				t.Fatalf("exported sh.parallel[%d] leaked key %q: %#v", i, forbidden, im)
			}
		}
	}

	// 2. Payload size & inline budget regressions matching deterministic stdio measurements.
	// 40-line sh.run stdout (40 * 47 = 1,880 bytes) serializes under 2,050 bytes with no === output === block.
	run40 := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Code:       `sh.run("awk 'BEGIN{for(i=1;i<=40;i++) printf \"line-%03d: xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\\n\", i}'")`,
	})
	if run40.Error != "" {
		t.Fatalf("40-line sh.run failed: %s", run40.Error)
	}
	fmtRun40 := formatExecResult(run40)
	if len(fmtRun40) >= 2050 {
		t.Fatalf("40-line sh.run formatted length = %d, want < 2050", len(fmtRun40))
	}
	if strings.Contains(fmtRun40, "=== output ===") {
		t.Fatalf("40-line sh.run must not contain duplicate === output === section")
	}

	// 40-line sh.wait stdout (1,880 bytes) serializes under 2,050 bytes with no === output === block.
	wait40 := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Code:       `var j = sh.spawn("awk 'BEGIN{for(i=1;i<=40;i++) printf \"line-%03d: xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\\n\", i}'"); sh.wait(j.jobId, 3000)`,
	})
	if wait40.Error != "" {
		t.Fatalf("40-line sh.wait failed: %s", wait40.Error)
	}
	fmtWait40 := formatExecResult(wait40)
	if len(fmtWait40) >= 2050 {
		t.Fatalf("40-line sh.wait formatted length = %d, want < 2050", len(fmtWait40))
	}
	if strings.Contains(fmtWait40, "=== output ===") {
		t.Fatalf("40-line sh.wait must not contain duplicate === output === section")
	}

	// 110-line sh.run stdout (110 * 47 = 5,170 bytes) fits inline without outputId truncation or === output === section.
	run110 := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Code:       `sh.run("awk 'BEGIN{for(i=1;i<=110;i++) printf \"line-%03d: xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\\n\", i}'")`,
	})
	if run110.Error != "" {
		t.Fatalf("110-line sh.run failed: %s", run110.Error)
	}
	fmtRun110 := formatExecResult(run110)
	if strings.Contains(fmtRun110, "outputId") {
		t.Fatalf("110-line sh.run (5,170B stdout) unexpectedly triggered outputId truncation: len=%d", len(fmtRun110))
	}
	if strings.Contains(fmtRun110, "=== output ===") {
		t.Fatalf("110-line sh.run must not contain duplicate === output === section")
	}

	// Two parallel 40-line sh.parallel commands (2 * 40 * 44 = 3,520 bytes) serialize under 3,900 bytes.
	par40 := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Code: `sh.parallel([
			"awk 'BEGIN{for(i=1;i<=40;i++) printf \"cmd1-%03d: yyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyy\\n\", i}'",
			"awk 'BEGIN{for(i=1;i<=40;i++) printf \"cmd2-%03d: zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz\\n\", i}'"
		])`,
	})
	if par40.Error != "" {
		t.Fatalf("two 40-line sh.parallel commands failed: %s", par40.Error)
	}
	fmtPar40 := formatExecResult(par40)
	if len(fmtPar40) >= 3900 {
		t.Fatalf("two 40-line sh.parallel formatted length = %d, want < 3900", len(fmtPar40))
	}
	if strings.Contains(fmtPar40, `"output":`) {
		t.Fatalf("sh.parallel response must not serialize duplicate output key")
	}
}

func TestJobManagerOwnershipScopingUnit(t *testing.T) {
	m := newJobManager()
	ws1 := t.TempDir()
	ws2 := t.TempDir()

	// Spawn a running job owned by ("sessA", ws1).
	jobA, err := m.Spawn("sessA", ws1, "printf 'secret-out\\n'; printf 'secret-err\\n' >&2; sleep 10", "")
	if err != nil {
		t.Fatalf("spawn jobA: %v", err)
	}
	defer func() { _, _ = m.Kill("sessA", ws1, jobA.id) }()

	// Spawn a stateless job owned by ("", ws1).
	jobStateless, err := m.Spawn("", ws1, "sleep 10", "")
	if err != nil {
		t.Fatalf("spawn jobStateless: %v", err)
	}
	defer func() { _, _ = m.Kill("", ws1, jobStateless.id) }()

	// Process-wide HasRunningJobs is true.
	if !m.HasRunningJobs() {
		t.Fatalf("expected HasRunningJobs() == true while jobs are running")
	}

	// Owner ("sessA", ws1) sees only jobA.
	listA := m.List("sessA", ws1)
	if len(listA) != 1 || listA[0].ID != jobA.id {
		t.Fatalf("expected List(sessA, ws1) == [%d], got %+v", jobA.id, listA)
	}
	runA := m.RunningSummaries("sessA", ws1)
	if len(runA) != 1 || runA[0].ID != jobA.id {
		t.Fatalf("expected RunningSummaries(sessA, ws1) == [%d], got %+v", jobA.id, runA)
	}

	// Stateless caller ("", ws1) sees only jobStateless.
	listStateless := m.List("", ws1)
	if len(listStateless) != 1 || listStateless[0].ID != jobStateless.id {
		t.Fatalf("expected List('', ws1) == [%d], got %+v", jobStateless.id, listStateless)
	}

	// Cross-session ("sessB", ws1), cross-workspace ("sessA", ws2), and stateless in ws2 ("", ws2)
	// cannot see, wait on, or kill jobA.
	wantErr := fmt.Sprintf("unknown job id %d", jobA.id)
	for _, tc := range []struct {
		name string
		sess string
		root string
	}{
		{name: "other_session_same_ws", sess: "sessB", root: ws1},
		{name: "same_session_other_ws", sess: "sessA", root: ws2},
		{name: "stateless_same_ws", sess: "", root: ws1},
		{name: "stateless_other_ws", sess: "", root: ws2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, s := range m.List(tc.sess, tc.root) {
				if s.ID == jobA.id {
					t.Fatalf("List(%q, %q) leaked jobA #%d", tc.sess, tc.root, jobA.id)
				}
			}
			for _, s := range m.RunningSummaries(tc.sess, tc.root) {
				if s.ID == jobA.id {
					t.Fatalf("RunningSummaries(%q, %q) leaked jobA #%d", tc.sess, tc.root, jobA.id)
				}
			}
			if _, err := m.Wait(context.Background(), tc.sess, tc.root, jobA.id, 50); err == nil || err.Error() != wantErr {
				t.Fatalf("Wait(%q, %q, %d) err = %v, want %q", tc.sess, tc.root, jobA.id, err, wantErr)
			}
			if _, err := m.Kill(tc.sess, tc.root, jobA.id); err == nil || err.Error() != wantErr {
				t.Fatalf("Kill(%q, %q, %d) err = %v, want %q", tc.sess, tc.root, jobA.id, err, wantErr)
			}
		})
	}

	// Verify jobA is still running after mismatched Kill attempts.
	runAAfter := m.RunningSummaries("sessA", ws1)
	if len(runAAfter) != 1 || runAAfter[0].ID != jobA.id || !runAAfter[0].Running {
		t.Fatalf("expected jobA to remain running after foreign Kill attempts, got %+v", runAAfter)
	}

	// Missing job ID produces the exact same error format.
	if _, err := m.Wait(context.Background(), "sessA", ws1, 999999, 50); err == nil || err.Error() != "unknown job id 999999" {
		t.Fatalf("missing Wait error = %v, want 'unknown job id 999999'", err)
	}
	if _, err := m.Kill("sessA", ws1, 999999); err == nil || err.Error() != "unknown job id 999999" {
		t.Fatalf("missing Kill error = %v, want 'unknown job id 999999'", err)
	}

	// Owner can kill both jobs; HasRunningJobs returns false afterwards.
	if _, err := m.Kill("sessA", ws1, jobA.id); err != nil {
		t.Fatalf("owner kill jobA: %v", err)
	}
	if !m.HasRunningJobs() {
		t.Fatalf("expected HasRunningJobs() == true while stateless job still runs")
	}
	if _, err := m.Kill("", ws1, jobStateless.id); err != nil {
		t.Fatalf("owner kill jobStateless: %v", err)
	}
	if m.HasRunningJobs() {
		t.Fatalf("expected HasRunningJobs() == false after all jobs killed")
	}
}

func TestJobManagerGlobalCapAcrossDistinctSessions(t *testing.T) {
	m := newJobManager()
	ws := t.TempDir()

	var spawned []*bgJob
	defer func() {
		for _, j := range spawned {
			_, _ = m.Kill(j.sessionID, j.canonicalRoot, j.id)
		}
	}()

	for i := range maxConcurrentJobs {
		sess := fmt.Sprintf("sess-%d", i)
		j, err := m.Spawn(sess, ws, "sleep 10", "")
		if err != nil {
			t.Fatalf("spawn %d (%s): %v", i, sess, err)
		}
		spawned = append(spawned, j)
	}

	if _, err := m.Spawn("sess-overflow", ws, "sleep 10", ""); err == nil || !strings.Contains(err.Error(), "background job cap reached") {
		t.Fatalf("expected background job cap error across distinct sessions, got: %v", err)
	}
}

func TestBackgroundJobIsolationIntegration(t *testing.T) {
	prev := globalJobs
	globalJobs = newJobManager()
	t.Cleanup(func() { globalJobs = prev })

	ws1 := t.TempDir()
	ws2 := t.TempDir()

	extractJobID := func(t *testing.T, v any) int {
		t.Helper()
		switch n := v.(type) {
		case int:
			return n
		case int64:
			return int(n)
		case float64:
			return int(n)
		default:
			t.Fatalf("unexpected jobId type %T: %#v", v, v)
			return 0
		}
	}

	t.Run("cross_session_and_cross_workspace_spawn", func(t *testing.T) {
		rSpawn := runCodeExec(ExecRequest{
			Cwd:       ws1,
			SessionId: "sess-a",
			Code:      `sh.spawn("printf 'hello-a\\n'; printf 'err-a\\n' >&2; sleep 10")`,
		})
		if rSpawn.Error != "" {
			t.Fatalf("sess-a spawn failed: %s", rSpawn.Error)
		}
		jobID := extractJobID(t, rSpawn.Result.(map[string]any)["jobId"])
		t.Cleanup(func() { _, _ = globalJobs.Kill("sess-a", rSpawn.resolvedCwd, jobID) })

		if len(rSpawn.RunningJobs) != 1 || rSpawn.RunningJobs[0].ID != jobID {
			t.Fatalf("expected sess-a RunningJobs to include #%d, got %+v", jobID, rSpawn.RunningJobs)
		}

		// Session B in same workspace sees empty sh.jobs(), empty RunningJobs, and gets unknown job id on wait/kill.
		rB := runCodeExec(ExecRequest{
			Cwd:       ws1,
			SessionId: "sess-b",
			Code: fmt.Sprintf(`
				var list = sh.jobs();
				var waitErr = "", killErr = "";
				try { sh.wait(%d, 50); } catch (e) { waitErr = String(e.message || e); }
				try { sh.kill(%d); } catch (e) { killErr = String(e.message || e); }
				({ count: list.length, waitErr: waitErr, killErr: killErr });
			`, jobID, jobID),
		})
		if rB.Error != "" {
			t.Fatalf("sess-b probe failed: %s", rB.Error)
		}
		if len(rB.RunningJobs) != 0 {
			t.Fatalf("sess-b RunningJobs leaked foreign job: %+v", rB.RunningJobs)
		}
		bm := rB.Result.(map[string]any)
		wantErr := fmt.Sprintf("unknown job id %d", jobID)
		if fmt.Sprint(bm["count"]) != "0" || !strings.Contains(fmt.Sprint(bm["waitErr"]), wantErr) || !strings.Contains(fmt.Sprint(bm["killErr"]), wantErr) {
			t.Fatalf("sess-b isolation failed: %+v", bm)
		}

		// Same session (sess-a) in a different workspace (ws2) cannot see, wait on, or kill ws1's job.
		rOtherWS := runCodeExec(ExecRequest{
			Cwd:       ws2,
			SessionId: "sess-a",
			Code: fmt.Sprintf(`
				var list = sh.jobs();
				var waitErr = "", killErr = "";
				try { sh.wait(%d, 50); } catch (e) { waitErr = String(e.message || e); }
				try { sh.kill(%d); } catch (e) { killErr = String(e.message || e); }
				({ count: list.length, waitErr: waitErr, killErr: killErr });
			`, jobID, jobID),
		})
		if rOtherWS.Error != "" {
			t.Fatalf("sess-a in ws2 failed: %s", rOtherWS.Error)
		}
		if len(rOtherWS.RunningJobs) != 0 {
			t.Fatalf("sess-a in ws2 RunningJobs leaked ws1 job: %+v", rOtherWS.RunningJobs)
		}
		wm := rOtherWS.Result.(map[string]any)
		if fmt.Sprint(wm["count"]) != "0" || !strings.Contains(fmt.Sprint(wm["waitErr"]), wantErr) || !strings.Contains(fmt.Sprint(wm["killErr"]), wantErr) {
			t.Fatalf("cross-workspace isolation failed: %+v", wm)
		}

		// Owning (sess-a, ws1) still sees job running, can read full output via sh.wait, and can kill it.
		rOwner := runCodeExec(ExecRequest{
			Cwd:       ws1,
			SessionId: "sess-a",
			Code: fmt.Sprintf(`
				var before = sh.jobs();
				var waited = null;
				for (var i = 0; i < 40; i++) {
					waited = sh.wait(%d, 25);
					if (waited.stdout === "hello-a\n" && waited.stderr === "err-a\n") break;
				}
				var killed = sh.kill(%d);
				({ count: before.length, wasRunning: killed.wasRunning, stdout: waited.stdout, stderr: waited.stderr });
			`, jobID, jobID),
		})
		if rOwner.Error != "" {
			t.Fatalf("owner control failed: %s", rOwner.Error)
		}
		om := rOwner.Result.(map[string]any)
		if fmt.Sprint(om["count"]) != "1" || om["wasRunning"] != true || om["stdout"] != "hello-a\n" || om["stderr"] != "err-a\n" {
			t.Fatalf("unexpected owner result: %+v", om)
		}
	})

	t.Run("stateless_isolation", func(t *testing.T) {
		rSpawn := runCodeExec(ExecRequest{
			Cwd:  ws1,
			Code: `sh.spawn("printf 'stateless-ok\\n'; sleep 10")`,
		})
		if rSpawn.Error != "" {
			t.Fatalf("stateless spawn failed: %s", rSpawn.Error)
		}
		jobID := extractJobID(t, rSpawn.Result.(map[string]any)["jobId"])
		t.Cleanup(func() { _, _ = globalJobs.Kill("", rSpawn.resolvedCwd, jobID) })

		// Named session in same ws1 cannot see or kill stateless job.
		rNamed := runCodeExec(ExecRequest{
			Cwd:       ws1,
			SessionId: "named-sess",
			Code: fmt.Sprintf(`
				var killErr = "";
				try { sh.kill(%d); } catch (e) { killErr = String(e.message || e); }
				({ count: sh.jobs().length, killErr: killErr });
			`, jobID),
		})
		if rNamed.Error != "" {
			t.Fatalf("named session check failed: %s", rNamed.Error)
		}
		if len(rNamed.RunningJobs) != 0 {
			t.Fatalf("named session leaked stateless RunningJobs: %+v", rNamed.RunningJobs)
		}
		nm := rNamed.Result.(map[string]any)
		if fmt.Sprint(nm["count"]) != "0" || !strings.Contains(fmt.Sprint(nm["killErr"]), fmt.Sprintf("unknown job id %d", jobID)) {
			t.Fatalf("named session accessed stateless job: %+v", nm)
		}

		// Stateless call in ws2 cannot see stateless job in ws1.
		rStatelessWS2 := runCodeExec(ExecRequest{
			Cwd:  ws2,
			Code: `sh.jobs().length`,
		})
		if rStatelessWS2.Error != "" || fmt.Sprint(rStatelessWS2.Result) != "0" || len(rStatelessWS2.RunningJobs) != 0 {
			t.Fatalf("stateless ws2 leaked ws1 job: res=%v running=%+v err=%s", rStatelessWS2.Result, rStatelessWS2.RunningJobs, rStatelessWS2.Error)
		}

		// Another stateless call in ws1 CAN see and kill it.
		rStatelessWS1 := runCodeExec(ExecRequest{
			Cwd:  ws1,
			Code: fmt.Sprintf(`({ count: sh.jobs().length, killed: sh.kill(%d).wasRunning })`, jobID),
		})
		if rStatelessWS1.Error != "" {
			t.Fatalf("stateless ws1 kill failed: %s", rStatelessWS1.Error)
		}
		sm := rStatelessWS1.Result.(map[string]any)
		if fmt.Sprint(sm["count"]) != "1" || sm["killed"] != true {
			t.Fatalf("expected stateless ws1 to access its own job, got %+v", sm)
		}
	})

	t.Run("detached_sh_run_and_sh_check_isolation", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			code string
		}{
			{name: "sh.run", code: `sh.run("sleep 10", { detachAfterMs: 50 })`},
			{name: "sh.check", code: `sh.check("sleep 10", { detachAfterMs: 50 })`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rDet := runCodeExec(ExecRequest{
					Cwd:       ws1,
					SessionId: "detach-owner",
					Code:      tc.code,
				})
				if rDet.Error != "" {
					t.Fatalf("%s detach failed: %s", tc.name, rDet.Error)
				}
				dm := rDet.Result.(map[string]any)
				if dm["detached"] != true {
					t.Fatalf("expected detached=true, got %+v", dm)
				}
				jobID := extractJobID(t, dm["jobId"])
				t.Cleanup(func() { _, _ = globalJobs.Kill("detach-owner", rDet.resolvedCwd, jobID) })

				// Foreign session cannot see, wait on, or kill detached job.
				rForeign := runCodeExec(ExecRequest{
					Cwd:       ws1,
					SessionId: "detach-other",
					Code: fmt.Sprintf(`
						var waitErr = "", killErr = "";
						try { sh.wait(%d, 50); } catch (e) { waitErr = String(e.message || e); }
						try { sh.kill(%d); } catch (e) { killErr = String(e.message || e); }
						({ count: sh.jobs().length, waitErr: waitErr, killErr: killErr });
					`, jobID, jobID),
				})
				if rForeign.Error != "" {
					t.Fatalf("foreign probe failed: %s", rForeign.Error)
				}
				if len(rForeign.RunningJobs) != 0 {
					t.Fatalf("foreign session saw detached job in RunningJobs: %+v", rForeign.RunningJobs)
				}
				fm := rForeign.Result.(map[string]any)
				wantErr := fmt.Sprintf("unknown job id %d", jobID)
				if fmt.Sprint(fm["count"]) != "0" || !strings.Contains(fmt.Sprint(fm["waitErr"]), wantErr) || !strings.Contains(fmt.Sprint(fm["killErr"]), wantErr) {
					t.Fatalf("detached job leaked to foreign session: %+v", fm)
				}

				// Owner can kill detached job.
				rKill := runCodeExec(ExecRequest{
					Cwd:       ws1,
					SessionId: "detach-owner",
					Code:      fmt.Sprintf(`sh.kill(%d)`, jobID),
				})
				if rKill.Error != "" {
					t.Fatalf("owner kill detached job failed: %s", rKill.Error)
				}
				if rKill.Result.(map[string]any)["wasRunning"] != true {
					t.Fatalf("expected detached job to still be running when owner killed it: %+v", rKill.Result)
				}
			})
		}
	})
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if data, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for pid file %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestJobManagerKillDetachedGrandchildReleasesSlot(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not available")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "detached.pid")
	t.Cleanup(func() {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
				killTestPIDAndGroup(pid)
			}
		}
	})

	m := newJobManager()
	t.Cleanup(m.KillAll)

	job, err := m.Spawn("sess-detached", dir, "setsid sleep 15 </dev/null & echo $! > detached.pid; wait", "")
	if err != nil {
		t.Fatalf("Spawn failed: %v", err)
	}
	// Wait until the detached grandchild has started and written its PID.
	_ = waitForPIDFile(t, pidFile, 2*time.Second)

	t0 := time.Now()
	res, err := m.Kill("sess-detached", dir, job.id)
	elapsed := time.Since(t0)
	if err != nil {
		t.Fatalf("Kill failed: %v", err)
	}
	if res["wasRunning"] != true {
		t.Fatalf("expected wasRunning=true, got %+v", res)
	}
	if res["running"] != false {
		t.Fatalf("expected running=false after Kill, got %+v (elapsed=%v)", res, elapsed)
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("expected Kill to release slot within 3s, took %v", elapsed)
	}

	m.mu.Lock()
	runningLen := len(m.running)
	m.mu.Unlock()
	if runningLen != 0 || m.HasRunningJobs() {
		t.Fatalf("expected 0 running jobs after Kill, got len(m.running)=%d HasRunningJobs=%v", runningLen, m.HasRunningJobs())
	}

	// Verify a new job can immediately use the freed slot.
	nextJob, err := m.Spawn("sess-detached", dir, "printf ok", "")
	if err != nil {
		t.Fatalf("Spawn after Kill failed: %v", err)
	}
	select {
	case <-nextJob.done:
	case <-time.After(2 * time.Second):
		t.Fatalf("follow-up job did not finish promptly")
	}
}

func TestJobManagerTTLExpiryReleasesSlot(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")

	m := newJobManager()
	m.maxLifetime = 300 * time.Millisecond
	t.Cleanup(m.KillAll)

	job, err := m.Spawn("sess-ttl", dir, "sleep 15 & echo $! > child.pid; wait", "")
	if err != nil {
		t.Fatalf("Spawn failed: %v", err)
	}
	childPID := waitForPIDFile(t, pidFile, 2*time.Second)

	select {
	case <-job.done:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected job.done to close automatically after TTL expiry")
	}

	m.mu.Lock()
	runningLen := len(m.running)
	m.mu.Unlock()
	if runningLen != 0 || m.HasRunningJobs() {
		t.Fatalf("expected 0 running jobs after TTL expiry, got len(m.running)=%d HasRunningJobs=%v", runningLen, m.HasRunningJobs())
	}
	waitForPIDDead(t, childPID, 1*time.Second)

	// Verify the freed slot can be reused.
	nextJob, err := m.Spawn("sess-ttl", dir, "printf ttl-ok", "")
	if err != nil {
		t.Fatalf("Spawn after TTL expiry failed: %v", err)
	}
	select {
	case <-nextJob.done:
	case <-time.After(2 * time.Second):
		t.Fatalf("follow-up job did not finish promptly")
	}
}

func TestRunShutdownKillsActiveJobs(t *testing.T) {
	prev := globalJobs
	globalJobs = newJobManager()
	t.Cleanup(func() {
		globalJobs.KillAll()
		globalJobs = prev
	})

	dir := t.TempDir()
	pidFile1 := filepath.Join(dir, "child1.pid")
	pidFile2 := filepath.Join(dir, "child2.pid")

	job1, err := globalJobs.Spawn("sess-shutdown", dir, "sleep 15 & echo $! > child1.pid; wait", "")
	if err != nil {
		t.Fatalf("Spawn job1 failed: %v", err)
	}
	job2, err := globalJobs.Spawn("", dir, "sleep 15 & echo $! > child2.pid; wait", "")
	if err != nil {
		t.Fatalf("Spawn job2 failed: %v", err)
	}
	pid1 := waitForPIDFile(t, pidFile1, 2*time.Second)
	pid2 := waitForPIDFile(t, pidFile2, 2*time.Second)

	code := run(
		nil,
		strings.NewReader(""),
		io.Discard,
		io.Discard,
		func(string) string { return "" },
		func(io.Reader, io.Writer, int) error { return nil },
	)
	if code != 0 {
		t.Fatalf("expected run() exit code 0, got %d", code)
	}

	select {
	case <-job1.done:
	default:
		t.Fatalf("expected job1.done to be closed after run() returned")
	}
	select {
	case <-job2.done:
	default:
		t.Fatalf("expected job2.done to be closed after run() returned")
	}
	if globalJobs.HasRunningJobs() {
		t.Fatalf("expected no running jobs after run() shutdown")
	}
	waitForPIDDead(t, pid1, 1*time.Second)
	waitForPIDDead(t, pid2, 1*time.Second)
}

func TestSessionResetAndEvictionKillsSessionJobs(t *testing.T) {
	prev := globalJobs
	globalJobs = newJobManager()
	t.Cleanup(func() {
		globalJobs.KillAll()
		globalJobs = prev
	})

	t.Run("resetSession", func(t *testing.T) {
		ws := t.TempDir()
		pidFileA := filepath.Join(ws, "a.pid")
		pidFileB := filepath.Join(ws, "b.pid")

		rA := runCodeExec(ExecRequest{
			Cwd:       ws,
			SessionId: "sess-reset-a",
			Code:      `sh.spawn("sleep 15 & echo $! > a.pid; wait")`,
		})
		if rA.Error != "" {
			t.Fatalf("spawn sess-reset-a failed: %s", rA.Error)
		}
		rB := runCodeExec(ExecRequest{
			Cwd:       ws,
			SessionId: "sess-reset-b",
			Code:      `sh.spawn("sleep 15 & echo $! > b.pid; wait")`,
		})
		if rB.Error != "" {
			t.Fatalf("spawn sess-reset-b failed: %s", rB.Error)
		}
		jobIDB, err := strconv.Atoi(fmt.Sprint(rB.Result.(map[string]any)["jobId"]))
		if err != nil || jobIDB <= 0 {
			t.Fatalf("unexpected jobId for sess-reset-b: %v (%v)", rB.Result, err)
		}
		t.Cleanup(func() { _, _ = globalJobs.Kill("sess-reset-b", rB.resolvedCwd, jobIDB) })

		pidA := waitForPIDFile(t, pidFileA, 2*time.Second)
		_ = waitForPIDFile(t, pidFileB, 2*time.Second)

		// Resetting sess-reset-a should terminate sess-reset-a's job only.
		rReset := runCodeExec(ExecRequest{
			Cwd:          ws,
			SessionId:    "sess-reset-a",
			ResetSession: true,
			Code:         `sh.jobs().filter(j => j.running).length`,
		})
		if rReset.Error != "" {
			t.Fatalf("reset sess-reset-a failed: %s", rReset.Error)
		}
		if fmt.Sprint(rReset.Result) != "0" {
			t.Fatalf("expected 0 running jobs in sess-reset-a after reset, got %v", rReset.Result)
		}
		waitForPIDDead(t, pidA, 1*time.Second)

		// sess-reset-b's job must still be running.
		if runningB := globalJobs.RunningSummaries("sess-reset-b", rB.resolvedCwd); len(runningB) != 1 {
			t.Fatalf("expected sess-reset-b job to remain running, got %+v", runningB)
		}

		// Resetting a read-only code_read session with the same sessionId must NOT kill sess-reset-b's job.
		rReadReset := runCodeExec(ExecRequest{
			Cwd:          ws,
			SessionId:    "sess-reset-b",
			ReadOnly:     true,
			ResetSession: true,
			Code:         `1 + 1`,
		})
		if rReadReset.Error != "" {
			t.Fatalf("read-only reset failed: %s", rReadReset.Error)
		}
		if runningB := globalJobs.RunningSummaries("sess-reset-b", rB.resolvedCwd); len(runningB) != 1 {
			t.Fatalf("expected read-only reset not to kill rw session job, got %+v", runningB)
		}
	})

	t.Run("eviction", func(t *testing.T) {
		ws := t.TempDir()
		pidEvictFile := filepath.Join(ws, "evict.pid")
		pidKeepFile := filepath.Join(ws, "keep.pid")

		pool := newSessionPool(1, time.Hour)
		t.Cleanup(pool.closeAll)

		_ = pool.acquire("sess-evict", false, false)
		jobEvict, err := globalJobs.Spawn("sess-evict", ws, "sleep 15 & echo $! > evict.pid; wait", "")
		if err != nil {
			t.Fatalf("Spawn sess-evict failed: %v", err)
		}
		jobKeep, err := globalJobs.Spawn("sess-keep", ws, "sleep 15 & echo $! > keep.pid; wait", "")
		if err != nil {
			t.Fatalf("Spawn sess-keep failed: %v", err)
		}
		t.Cleanup(func() { _, _ = globalJobs.Kill("sess-keep", ws, jobKeep.id) })

		pidEvict := waitForPIDFile(t, pidEvictFile, 2*time.Second)
		_ = waitForPIDFile(t, pidKeepFile, 2*time.Second)

		// Acquiring another session when maxSessions=1 evicts sess-evict and kills its jobs.
		_ = pool.acquire("sess-other", false, false)

		select {
		case <-jobEvict.done:
		default:
			t.Fatalf("expected evicted session's job.done to be closed")
		}
		waitForPIDDead(t, pidEvict, 1*time.Second)

		// Unrelated session's job must remain running.
		if runningKeep := globalJobs.RunningSummaries("sess-keep", ws); len(runningKeep) != 1 {
			t.Fatalf("expected sess-keep job to remain running after sess-evict eviction, got %+v", runningKeep)
		}
	})
}

func registerTestPruneJob(m *jobManager, id int, running bool, doneAt time.Time) *bgJob {
	doneCh := make(chan struct{})
	if !running {
		close(doneCh)
	}
	j := &bgJob{
		id:        id,
		cmd:       fmt.Sprintf("job-%d", id),
		startedAt: doneAt.Add(-time.Second),
		done:      doneCh,
		stdout:    makeCappedBuf(""),
		stderr:    makeCappedBuf(""),
		running:   running,
	}
	if !running {
		j.doneAt = doneAt
	}
	m.mu.Lock()
	m.registerJobLocked(j)
	m.mu.Unlock()
	return j
}

func TestPruneFinishedLockedEviction(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	t.Run("below_cap_unchanged", func(t *testing.T) {
		m := newJobManager()
		for i := 1; i < maxRetainedJobs; i++ {
			registerTestPruneJob(m, i, false, base.Add(time.Duration(i)*time.Second))
		}

		m.mu.Lock()
		m.pruneFinishedLocked()
		gotLen := len(m.jobs)
		m.mu.Unlock()

		if gotLen != maxRetainedJobs-1 {
			t.Fatalf("expected %d jobs unchanged below cap, got %d", maxRetainedJobs-1, gotLen)
		}
		for i := 1; i < maxRetainedJobs; i++ {
			if _, ok := m.jobs[i]; !ok {
				t.Fatalf("expected job %d to remain when below cap", i)
			}
		}
	})

	t.Run("at_cap_evicts_earliest_doneAt_out_of_id_order", func(t *testing.T) {
		m := newJobManager()
		// Assign doneAt out of job-ID order: ID 17 is earliest, ID 1 is much later.
		const oldestID = 17
		for i := 1; i <= maxRetainedJobs; i++ {
			offset := time.Duration(i+10) * time.Second
			if i == oldestID {
				offset = 0
			}
			registerTestPruneJob(m, i, false, base.Add(offset))
		}

		m.mu.Lock()
		m.pruneFinishedLocked()
		gotLen := len(m.jobs)
		_, oldestExists := m.jobs[oldestID]
		_, id1Exists := m.jobs[1]
		m.mu.Unlock()

		if gotLen != maxRetainedJobs-1 {
			t.Fatalf("expected %d jobs after pruning at cap, got %d", maxRetainedJobs-1, gotLen)
		}
		if oldestExists {
			t.Fatalf("expected earliest doneAt job %d to be evicted", oldestID)
		}
		if !id1Exists {
			t.Fatalf("expected lower-ID newer job 1 to remain")
		}
	})

	t.Run("above_cap_evicts_multiple_in_doneAt_order", func(t *testing.T) {
		m := newJobManager()
		total := maxRetainedJobs + 3
		// Make 4 non-sequential IDs the earliest doneAt values so 4 jobs must be evicted.
		earliestIDs := map[int]time.Duration{
			25: 1 * time.Second,
			4:  2 * time.Second,
			33: 3 * time.Second,
			12: 4 * time.Second,
		}
		for i := 1; i <= total; i++ {
			offset, isEarly := earliestIDs[i]
			if !isEarly {
				offset = time.Duration(100+i) * time.Second
			}
			registerTestPruneJob(m, i, false, base.Add(offset))
		}

		m.mu.Lock()
		m.pruneFinishedLocked()
		gotLen := len(m.jobs)
		m.mu.Unlock()

		if gotLen != maxRetainedJobs-1 {
			t.Fatalf("expected %d jobs after pruning above cap, got %d", maxRetainedJobs-1, gotLen)
		}
		for id := range earliestIDs {
			if _, ok := m.jobs[id]; ok {
				t.Fatalf("expected earliest finished job %d to be evicted", id)
			}
		}
		for i := 1; i <= total; i++ {
			if _, isEarly := earliestIDs[i]; isEarly {
				continue
			}
			if _, ok := m.jobs[i]; !ok {
				t.Fatalf("expected newer finished job %d to remain", i)
			}
		}
	})

	t.Run("equal_doneAt_timestamps", func(t *testing.T) {
		m := newJobManager()
		total := maxRetainedJobs + 2 // must evict 3 jobs to reach maxRetainedJobs - 1
		strictlyOldestID := 29
		tiedIDs := map[int]bool{3: true, 11: true, 19: true, 27: true}

		for i := 1; i <= total; i++ {
			var doneAt time.Time
			switch {
			case i == strictlyOldestID:
				doneAt = base
			case tiedIDs[i]:
				doneAt = base.Add(10 * time.Second)
			default:
				doneAt = base.Add(time.Duration(100+i) * time.Second)
			}
			registerTestPruneJob(m, i, false, doneAt)
		}

		m.mu.Lock()
		m.pruneFinishedLocked()
		gotLen := len(m.jobs)
		m.mu.Unlock()

		if gotLen != maxRetainedJobs-1 {
			t.Fatalf("expected %d jobs after pruning with tied doneAt, got %d", maxRetainedJobs-1, gotLen)
		}
		if _, ok := m.jobs[strictlyOldestID]; ok {
			t.Fatalf("expected strictly oldest job %d to be evicted", strictlyOldestID)
		}
		tiedEvicted := 0
		for id := range tiedIDs {
			if _, ok := m.jobs[id]; !ok {
				tiedEvicted++
			}
		}
		if tiedEvicted != 2 {
			t.Fatalf("expected exactly 2 of the 4 tied jobs to be evicted, got %d", tiedEvicted)
		}
		for i := 1; i <= total; i++ {
			if i == strictlyOldestID || tiedIDs[i] {
				continue
			}
			if _, ok := m.jobs[i]; !ok {
				t.Fatalf("expected strictly newer job %d to remain", i)
			}
		}
	})
}

func TestPruneFinishedLockedPreservesRunningJobs(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	t.Run("mixed_running_and_finished", func(t *testing.T) {
		m := newJobManager()
		runningIDs := map[int]bool{1: true, 2: true, 5: true, 10: true, 20: true}
		oldestFinishedID := 24

		for i := 1; i <= maxRetainedJobs; i++ {
			if runningIDs[i] {
				// Running jobs have zero doneAt (which is Before any non-zero time) and must still be skipped.
				registerTestPruneJob(m, i, true, base)
				continue
			}
			offset := time.Duration(50+i) * time.Second
			if i == oldestFinishedID {
				offset = 5 * time.Second
			}
			registerTestPruneJob(m, i, false, base.Add(offset))
		}

		m.mu.Lock()
		m.pruneFinishedLocked()
		gotLen := len(m.jobs)
		m.mu.Unlock()

		if gotLen != maxRetainedJobs-1 {
			t.Fatalf("expected %d jobs after pruning mixed map, got %d", maxRetainedJobs-1, gotLen)
		}
		for id := range runningIDs {
			if _, ok := m.jobs[id]; !ok {
				t.Fatalf("expected running job %d to be preserved", id)
			}
		}
		if _, ok := m.jobs[oldestFinishedID]; ok {
			t.Fatalf("expected oldest finished job %d to be evicted", oldestFinishedID)
		}
	})

	t.Run("all_running_exits_without_eviction", func(t *testing.T) {
		m := newJobManager()
		for i := 1; i <= maxRetainedJobs; i++ {
			registerTestPruneJob(m, i, true, base.Add(time.Duration(i)*time.Second))
		}

		m.mu.Lock()
		m.pruneFinishedLocked()
		gotLen := len(m.jobs)
		m.mu.Unlock()

		if gotLen != maxRetainedJobs {
			t.Fatalf("expected all %d running jobs to remain without eviction, got %d", maxRetainedJobs, gotLen)
		}
		for i := 1; i <= maxRetainedJobs; i++ {
			if _, ok := m.jobs[i]; !ok {
				t.Fatalf("expected running job %d to remain", i)
			}
		}
	})

	t.Run("above_cap_stops_when_only_running_remain", func(t *testing.T) {
		m := newJobManager()
		runningCount := maxRetainedJobs + 1
		for i := 1; i <= runningCount; i++ {
			registerTestPruneJob(m, i, true, base.Add(time.Duration(i)*time.Second))
		}
		finishedID1 := runningCount + 1
		finishedID2 := runningCount + 2
		registerTestPruneJob(m, finishedID1, false, base.Add(1*time.Second))
		registerTestPruneJob(m, finishedID2, false, base.Add(2*time.Second))

		m.mu.Lock()
		m.pruneFinishedLocked()
		gotLen := len(m.jobs)
		m.mu.Unlock()

		if gotLen != runningCount {
			t.Fatalf("expected %d running jobs to remain after evicting all finished jobs, got %d", runningCount, gotLen)
		}
		if _, ok := m.jobs[finishedID1]; ok {
			t.Fatalf("expected finished job %d to be evicted", finishedID1)
		}
		if _, ok := m.jobs[finishedID2]; ok {
			t.Fatalf("expected finished job %d to be evicted", finishedID2)
		}
	})
}

func TestSpawnPrunesOldestFinishedJob(t *testing.T) {
	m := newJobManager()
	dir := t.TempDir()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	const oldestID = 19
	const secondOldestID = 7
	for i := 1; i <= maxRetainedJobs; i++ {
		offset := time.Duration(100+i) * time.Second
		switch i {
		case oldestID:
			offset = 1 * time.Second
		case secondOldestID:
			offset = 2 * time.Second
		}
		registerTestPruneJob(m, i, false, base.Add(offset))
	}
	m.mu.Lock()
	m.seq = maxRetainedJobs
	m.mu.Unlock()

	j1, err := m.Spawn("", dir, "true", "")
	if err != nil {
		t.Fatalf("Spawn 1 failed: %v", err)
	}
	select {
	case <-j1.done:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for spawned job %d", j1.id)
	}

	m.mu.Lock()
	gotLen := len(m.jobs)
	_, hasOldest := m.jobs[oldestID]
	_, hasSecondOldest := m.jobs[secondOldestID]
	_, hasSpawned1 := m.jobs[j1.id]
	m.mu.Unlock()

	if gotLen != maxRetainedJobs {
		t.Fatalf("expected len(m.jobs) == %d after Spawn 1, got %d", maxRetainedJobs, gotLen)
	}
	if hasOldest {
		t.Fatalf("expected oldest finished job %d to be evicted by Spawn 1", oldestID)
	}
	if !hasSecondOldest {
		t.Fatalf("expected second-oldest finished job %d to remain after Spawn 1", secondOldestID)
	}
	if !hasSpawned1 {
		t.Fatalf("expected spawned job %d to be retained in m.jobs", j1.id)
	}

	j2, err := m.Spawn("", dir, "true", "")
	if err != nil {
		t.Fatalf("Spawn 2 failed: %v", err)
	}
	select {
	case <-j2.done:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for spawned job %d", j2.id)
	}

	m.mu.Lock()
	gotLen2 := len(m.jobs)
	_, hasSecondOldestAfter2 := m.jobs[secondOldestID]
	_, hasSpawned2 := m.jobs[j2.id]
	m.mu.Unlock()

	if gotLen2 != maxRetainedJobs {
		t.Fatalf("expected len(m.jobs) == %d after Spawn 2, got %d", maxRetainedJobs, gotLen2)
	}
	if hasSecondOldestAfter2 {
		t.Fatalf("expected second-oldest finished job %d to be evicted by Spawn 2", secondOldestID)
	}
	if !hasSpawned2 {
		t.Fatalf("expected spawned job %d to be retained in m.jobs", j2.id)
	}
}

func TestPruneFinishedLockedConcurrentMarkJobFinishedRace(t *testing.T) {
	m := newJobManager()
	base := time.Now().Add(-time.Hour)

	// Pre-fill finished jobs so m.jobs starts at maxRetainedJobs.
	nextID := 1
	for range maxRetainedJobs {
		registerTestPruneJob(m, nextID, false, base.Add(time.Duration(nextID)*time.Millisecond))
		nextID++
	}

	// Register a batch of running jobs that worker goroutines will finish concurrently.
	const numWorkers = 4
	const jobsPerWorker = 40
	workerJobs := make([][]*bgJob, numWorkers)
	for w := range numWorkers {
		workerJobs[w] = make([]*bgJob, jobsPerWorker)
		for i := range jobsPerWorker {
			j := registerTestPruneJob(m, nextID, true, base)
			workerJobs[w][i] = j
			nextID++
		}
	}

	stopPruner := make(chan struct{})
	var prunerWG sync.WaitGroup
	prunerWG.Add(1)
	go func() {
		defer prunerWG.Done()
		extraID := nextID + 1000
		for {
			select {
			case <-stopPruner:
				return
			default:
			}
			m.mu.Lock()
			if len(m.jobs) < maxRetainedJobs {
				doneCh := make(chan struct{})
				close(doneCh)
				m.registerJobLocked(&bgJob{
					id:        extraID,
					cmd:       "filler",
					startedAt: base,
					doneAt:    time.Now(),
					done:      doneCh,
					stdout:    makeCappedBuf(""),
					stderr:    makeCappedBuf(""),
					running:   false,
				})
				extraID++
			}
			m.pruneFinishedLocked()
			m.mu.Unlock()
		}
	}()

	var finishWG sync.WaitGroup
	for w := range numWorkers {
		finishWG.Add(1)
		go func(jobs []*bgJob) {
			defer finishWG.Done()
			for idx, j := range jobs {
				m.markJobFinished(j, 0, base.Add(time.Duration(idx+1)*time.Second))
				close(j.done)
			}
		}(workerJobs[w])
	}

	finishWG.Wait()
	close(stopPruner)
	prunerWG.Wait()

	m.mu.Lock()
	m.pruneFinishedLocked()
	gotJobs := len(m.jobs)
	gotRunning := len(m.running)
	m.mu.Unlock()

	if gotRunning != 0 {
		t.Fatalf("expected 0 running entries in m.running after all finishers complete, got %d", gotRunning)
	}
	if rc := m.runningCount.Load(); rc != 0 {
		t.Fatalf("expected runningCount == 0 after all finishers complete, got %d", rc)
	}
	if gotJobs != maxRetainedJobs-1 {
		t.Fatalf("expected %d retained jobs after final prune, got %d", maxRetainedJobs-1, gotJobs)
	}
}

func TestDetachedShellRunAndCheckResultContracts(t *testing.T) {
	dir := t.TempDir()
	allowShell := true

	t.Run("detached_sh_run_partial_output_and_helpers", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:        dir,
			AllowShell: &allowShell,
			Code: `
var r = sh.run("printf '{\"k\":42}\\n'; printf 'warn\\n' >&2; sleep 3", { detachAfterMs: 250 });
var keys = Object.keys(r);
var leaked = ["output", "out", "text", "lines", "json"].some(function(k) { return keys.includes(k); });
var lines = r.lines();
var parsed = r.json();
var killed = sh.kill(r.jobId);
({
	detached: r.detached,
	running: r.running,
	ok: r.ok,
	code: r.code,
	timedOut: r.timedOut,
	durationIsNum: typeof r.durationMs === "number" && r.durationMs >= 0,
	elapsedMatchesDuration: r.elapsedMs === r.durationMs,
	stdout: r.stdout,
	stderr: r.stderr,
	output: r.output,
	outMatchesOutput: r.out === r.output,
	textMatchesStdout: r.text() === r.stdout,
	linesLen: lines.length,
	line0: lines[0],
	jsonK: parsed.k,
	leaked: leaked,
	killed: killed.killed,
	raw: r
});
`,
		})
		if res.Error != "" {
			t.Fatalf("detached sh.run failed: %s", res.Error)
		}
		m := res.Result.(map[string]any)
		if m["detached"] != true || m["running"] != true || m["ok"] != false || m["code"] != int64(0) || m["timedOut"] != false {
			t.Fatalf("unexpected detached sh.run status fields: %#v", m)
		}
		if m["durationIsNum"] != true || m["elapsedMatchesDuration"] != true {
			t.Fatalf("unexpected detached sh.run timing fields: %#v", m)
		}
		if m["stdout"] != "{\"k\":42}\n" || m["stderr"] != "warn\n" {
			t.Fatalf("unexpected detached sh.run streams: %#v", m)
		}
		if m["output"] != "{\"k\":42}\n[stderr]\nwarn\n" || m["outMatchesOutput"] != true {
			t.Fatalf("unexpected detached sh.run .output/.out: %#v", m)
		}
		if m["textMatchesStdout"] != true || m["linesLen"] != int64(1) || m["line0"] != "{\"k\":42}" || m["jsonK"] != int64(42) {
			t.Fatalf("unexpected detached sh.run prototype helper results: %#v", m)
		}
		if m["leaked"] != false {
			t.Fatalf("detached sh.run leaked accessor/prototype keys in Object.keys: %#v", m)
		}
		raw := m["raw"].(map[string]any)
		for _, forbidden := range []string{"output", "out", "text", "lines", "json"} {
			if _, exists := raw[forbidden]; exists {
				t.Fatalf("detached sh.run Export() leaked key %q: %#v", forbidden, raw)
			}
		}
		if _, exists := raw["durationMs"]; !exists {
			t.Fatalf("detached sh.run Export() missing durationMs: %#v", raw)
		}
		if _, exists := raw["elapsedMs"]; !exists {
			t.Fatalf("detached sh.run Export() missing elapsedMs: %#v", raw)
		}
	})

	t.Run("detached_sh_run_empty_output_edge_cases", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:        dir,
			AllowShell: &allowShell,
			Code: `
var r = sh.run("sleep 3", { detachAfterMs: 50 });
var jsonErr = "";
try {
	r.json();
} catch (e) {
	jsonErr = String(e);
}
var lines = r.lines();
var killed = sh.kill(r.jobId);
({
	ok: r.ok,
	code: r.code,
	timedOut: r.timedOut,
	durationIsNum: typeof r.durationMs === "number" && r.durationMs >= 0,
	elapsedMatchesDuration: r.elapsedMs === r.durationMs,
	emptyStreams: r.stdout === "" && r.stderr === "" && r.output === "" && r.out === "" && r.text() === "",
	linesIsEmptyArray: Array.isArray(lines) && lines.length === 0,
	jsonErr: jsonErr,
	killed: killed.killed
});
`,
		})
		if res.Error != "" {
			t.Fatalf("detached sh.run empty output test failed: %s", res.Error)
		}
		m := res.Result.(map[string]any)
		if m["ok"] != false || m["code"] != int64(0) || m["timedOut"] != false {
			t.Fatalf("unexpected empty detached sh.run status: %#v", m)
		}
		if m["durationIsNum"] != true || m["elapsedMatchesDuration"] != true || m["emptyStreams"] != true || m["linesIsEmptyArray"] != true {
			t.Fatalf("unexpected empty detached sh.run assertions: %#v", m)
		}
		if errStr, _ := m["jsonErr"].(string); !strings.Contains(errStr, "shell result .json() parse error") {
			t.Fatalf("expected .json() parse error on empty detached output, got %q", errStr)
		}
	})

	t.Run("detached_sh_check_partial_output_and_duration", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:        dir,
			AllowShell: &allowShell,
			Code: `
var d = sh.check("printf 'partial_out\\n'; printf 'partial_err\\n' >&2; sleep 3", { detachAfterMs: 250 });
var keys = Object.keys(d);
var leaked = ["stdout", "stderr", "output", "out"].some(function(k) { return keys.includes(k); });
var killed = sh.kill(d.jobId);
({
	detached: d.detached,
	running: d.running,
	ok: d.ok,
	code: d.code,
	timedOut: d.timedOut,
	durationIsNum: typeof d.durationMs === "number" && d.durationMs >= 0,
	stdout: d.stdout,
	stderr: d.stderr,
	output: d.output,
	outMatchesOutput: d.out === d.output,
	leaked: leaked,
	killed: killed.killed,
	raw: d
});
`,
		})
		if res.Error != "" {
			t.Fatalf("detached sh.check with partial output failed: %s", res.Error)
		}
		m := res.Result.(map[string]any)
		if m["detached"] != true || m["running"] != true || m["ok"] != false || m["code"] != int64(0) || m["timedOut"] != false {
			t.Fatalf("unexpected detached sh.check status fields: %#v", m)
		}
		if m["durationIsNum"] != true {
			t.Fatalf("expected numeric non-negative durationMs on detached sh.check: %#v", m)
		}
		if m["stdout"] != "partial_out\n" || m["stderr"] != "partial_err\n" {
			t.Fatalf("expected partial stdout/stderr on detached sh.check: %#v", m)
		}
		if m["output"] != "partial_out\n[stderr]\npartial_err\n" || m["outMatchesOutput"] != true {
			t.Fatalf("expected combined .output/.out on detached sh.check: %#v", m)
		}
		if m["leaked"] != false {
			t.Fatalf("detached sh.check leaked non-enumerable stream keys in Object.keys: %#v", m)
		}
		raw := m["raw"].(map[string]any)
		for _, forbidden := range []string{"stdout", "stderr", "output", "out"} {
			if _, exists := raw[forbidden]; exists {
				t.Fatalf("detached sh.check Export() leaked key %q: %#v", forbidden, raw)
			}
		}
		if _, exists := raw["durationMs"]; !exists {
			t.Fatalf("detached sh.check Export() missing durationMs: %#v", raw)
		}
	})
}

