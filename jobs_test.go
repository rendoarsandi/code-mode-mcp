package main

import (
	"context"
	"fmt"
	"math/rand"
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
		for i := 0; i < n; i++ {
			b.WriteString(tokens[rng.Intn(len(tokens))])
		}
		return b.String()
	}
	for i := 0; i < 500; i++ {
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
	if got := m.RunningSummaries(); got != nil {
		t.Fatalf("expected nil for empty manager, got %#v", got)
	}

	// 2. Manager with only finished jobs returns nil slice.
	mFinished := makeFinishedJobManagerWith4MiBJobs(4)
	if got := mFinished.RunningSummaries(); got != nil {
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
		m.jobs[id] = j
		return j
	}
	addJob(10, true, "cmd-10", "out10\n", "err10\n")
	addJob(3, false, "cmd-3", "out3\n", "")
	addJob(2, true, "cmd-2", "hello", "")
	addJob(7, false, "cmd-7", "", "err7")
	addJob(5, true, "cmd-5", "", "warn5\n")

	got := m.RunningSummaries()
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
		for i := 0; i < 200; i++ {
			for _, s := range m.RunningSummaries() {
				if !s.Running {
					t.Errorf("RunningSummaries returned non-running job: %+v", s)
				}
			}
		}
	}()
	for _, id := range []int{2, 5, 10} {
		j := m.jobs[id]
		j.mu.Lock()
		j.running = false
		j.doneAt = time.Now()
		j.mu.Unlock()
		close(j.done)
	}
	wg.Wait()
	if after := m.RunningSummaries(); after != nil {
		t.Fatalf("expected nil after all jobs completed, got %#v", after)
	}
}

func TestJobManagerListWaitKillAndFormatExecResult(t *testing.T) {
	m := newJobManager()
	dir := t.TempDir()

	j1, err := m.Spawn(dir, "printf 'out1\\nout2\\n'; printf 'err1\\n' >&2", "")
	if err != nil {
		t.Fatalf("spawn j1: %v", err)
	}
	waitRes, err := m.Wait(context.Background(), j1.id, 3000)
	if err != nil {
		t.Fatalf("wait j1: %v", err)
	}
	if waitRes["done"] != true || waitRes["running"] != false || waitRes["ok"] != true || waitRes["code"] != 0 {
		t.Fatalf("unexpected wait result: %+v", waitRes)
	}
	if waitRes["stdout"] != "out1\nout2\n" || waitRes["stderr"] != "err1\n" || waitRes["output"] != "out1\nout2\n[stderr]\nerr1\n" {
		t.Fatalf("unexpected wait output streams: %+v", waitRes)
	}

	j2, err := m.Spawn(dir, "sleep 10", "")
	if err != nil {
		t.Fatalf("spawn j2: %v", err)
	}
	defer func() { _, _ = m.Kill(j2.id) }()

	list := m.List()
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

	running := m.RunningSummaries()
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

	killRes, err := m.Kill(j2.id)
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
			if got := m.RunningSummaries(); got != nil {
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
			got := m.List()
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
			_ = m.RunningSummaries()
		}
	})
	b.Run("32FinishedJobs4MiB", func(b *testing.B) {
		m := makeFinishedJobManagerWith4MiBJobs(maxRetainedJobs)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = m.RunningSummaries()
		}
	})
}

func BenchmarkJobManagerList(b *testing.B) {
	b.Run("0Jobs", func(b *testing.B) {
		m := newJobManager()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = m.List()
		}
	})
	b.Run("32FinishedJobs4MiB", func(b *testing.B) {
		m := makeFinishedJobManagerWith4MiBJobs(maxRetainedJobs)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = m.List()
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
