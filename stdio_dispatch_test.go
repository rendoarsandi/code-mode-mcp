package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestStdioFastPathAndReadDoNotBlockBehindSlowExec(t *testing.T) {
	t.Cleanup(func() { setServerDefaultCwd("") })
	tmp := t.TempDir()
	mustWriteFile(t, filepath.Join(tmp, "note.txt"), "fast-read-ok\n")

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
		err := serveStdio(inR, outW)
		_ = outW.Close()
		srvDone <- err
	}()

	slowReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"code":"sh.run('sleep 0.3'); print('slow-done')"}}}`+"\n", mustJSON(tmp))
	pingReq := `{"jsonrpc":"2.0","id":2,"method":"ping"}` + "\n"
	readReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%s,"code":"fs.read('note.txt')"}}}`+"\n", mustJSON(tmp))

	if _, err := inW.WriteString(slowReq); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)

	tFast := time.Now()
	if _, err := inW.WriteString(pingReq + readReq); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()

	var order []string
	elapsed := make(map[string]time.Duration)
	rawByID := make(map[string]string)

	scanner := bufio.NewScanner(outR)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		var resp rpcResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("invalid json response %q: %v", line, err)
		}
		id := string(resp.ID)
		order = append(order, id)
		elapsed[id] = time.Since(tFast)
		rawByID[id] = line
	}
	_ = outR.Close()
	_ = inR.Close()
	if err := <-srvDone; err != nil {
		t.Fatalf("serveStdio error: %v", err)
	}

	if len(order) != 3 {
		t.Fatalf("expected 3 responses, got %d (%v)", len(order), order)
	}
	if order[2] != "1" {
		t.Fatalf("expected slow code_exec (id=1) to return last, got order %v (elapsed=%v)", order, elapsed)
	}
	if elapsed["2"] >= 100*time.Millisecond {
		t.Fatalf("expected ping to complete quickly (<100ms), got %v", elapsed["2"])
	}
	if elapsed["3"] >= 100*time.Millisecond {
		t.Fatalf("expected code_read to complete quickly (<100ms), got %v", elapsed["3"])
	}
	if !strings.Contains(rawByID["3"], "fast-read-ok") || strings.Contains(rawByID["3"], `"isError":true`) {
		t.Fatalf("unexpected code_read response: %s", rawByID["3"])
	}
	if !strings.Contains(rawByID["1"], "slow-done") || strings.Contains(rawByID["1"], `"isError":true`) {
		t.Fatalf("unexpected code_exec response: %s", rawByID["1"])
	}
}

func TestStdioFastPathControlMethodsWhenWorkerPoolSaturated(t *testing.T) {
	t.Cleanup(func() { setServerDefaultCwd("") })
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
		// Saturate a 1-worker pool with one 300ms code_exec.
		err := serveStdioWithWorkers(inR, outW, 1)
		_ = outW.Close()
		srvDone <- err
	}()

	slowReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"code":"sh.run('sleep 0.3'); print('done')"}}}`+"\n", mustJSON(tmp))
	if _, err := inW.WriteString(slowReq); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)

	tFast := time.Now()
	fastBatch := strings.Join([]string{
		`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":3,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"code_api","arguments":{}}}`,
	}, "\n") + "\n"
	if _, err := inW.WriteString(fastBatch); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()

	var order []string
	elapsed := make(map[string]time.Duration)
	scanner := bufio.NewScanner(outR)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		var resp rpcResponse
		if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		id := string(resp.ID)
		order = append(order, id)
		elapsed[id] = time.Since(tFast)
	}
	_ = outR.Close()
	_ = inR.Close()
	if err := <-srvDone; err != nil {
		t.Fatalf("serveStdioWithWorkers error: %v", err)
	}

	if len(order) != 5 {
		t.Fatalf("expected 5 responses, got %d (%v)", len(order), order)
	}
	if order[4] != "1" {
		t.Fatalf("expected all fast-path control RPCs to finish before slow code_exec, got order %v", order)
	}
	for _, id := range []string{"2", "3", "4", "5"} {
		if elapsed[id] >= 100*time.Millisecond {
			t.Fatalf("expected fast-path id=%s to finish under 100ms, got %v", id, elapsed[id])
		}
	}
}

func TestStdioBatchConcurrentExec(t *testing.T) {
	t.Cleanup(func() { setServerDefaultCwd("") })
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
		err := serveStdio(inR, outW)
		_ = outW.Close()
		srvDone <- err
	}()

	start := time.Now()
	for id := 1; id <= 4; id++ {
		req := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"code":"sh.run('sleep 0.15'); print('worker-%d')"}}}`+"\n", id, mustJSON(tmp), id)
		if _, err := inW.WriteString(req); err != nil {
			t.Fatal(err)
		}
	}
	_ = inW.Close()

	var lines []string
	scanner := bufio.NewScanner(outR)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	wall := time.Since(start)
	_ = outR.Close()
	_ = inR.Close()
	if err := <-srvDone; err != nil {
		t.Fatalf("serveStdio error: %v", err)
	}

	byID := parseRPCResponsesByID(t, strings.Join(lines, "\n"))
	if len(byID) != 4 {
		t.Fatalf("expected 4 responses, got %d", len(byID))
	}
	for id := 1; id <= 4; id++ {
		line := byID[strconv.Itoa(id)]
		if strings.Contains(line, `"isError":true`) || !strings.Contains(line, fmt.Sprintf("worker-%d", id)) {
			t.Fatalf("unexpected response for id=%d: %s", id, line)
		}
	}
	if wall >= 300*time.Millisecond {
		t.Fatalf("expected 4 concurrent 150ms code_exec calls to finish under 300ms, got %v", wall)
	}
}

func TestStdioConcurrentWriterSafety(t *testing.T) {
	t.Cleanup(func() { setServerDefaultCwd("") })
	tmp := t.TempDir()
	mustWriteFile(t, filepath.Join(tmp, "f.txt"), "payload\n")

	var reqs []string
	for id := 1; id <= 32; id++ {
		switch id % 4 {
		case 0:
			reqs = append(reqs, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"ping"}`, id))
		case 1:
			reqs = append(reqs, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%s,"code":"fs.read('f.txt') + '-%d'"}}}`, id, mustJSON(tmp), id))
		case 2:
			reqs = append(reqs, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"code":"print('exec-%d'); %d * 2"}}}`, id, mustJSON(tmp), id, id))
		case 3:
			reqs = append(reqs, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"code_api","arguments":{}}}`, id))
		}
	}

	var out bytes.Buffer
	if err := serveStdio(strings.NewReader(strings.Join(reqs, "\n")+"\n"), &out); err != nil {
		t.Fatalf("serveStdio error: %v", err)
	}

	byID := parseRPCResponsesByID(t, out.String())
	if len(byID) != 32 {
		t.Fatalf("expected 32 unique valid JSON responses, got %d", len(byID))
	}
	for id := 1; id <= 32; id++ {
		key := strconv.Itoa(id)
		line, ok := byID[key]
		if !ok {
			t.Fatalf("missing response for id=%d", id)
		}
		if strings.Contains(line, `"isError":true`) {
			t.Fatalf("unexpected error for id=%d: %s", id, line)
		}
	}
}

func TestStdioSessionResetDoesNotBlockUnrelatedSession(t *testing.T) {
	t.Cleanup(func() { setServerDefaultCwd("") })
	tmp := t.TempDir()
	busySess := fmt.Sprintf("busy-%d", time.Now().UnixNano())
	otherSess := fmt.Sprintf("other-%d", time.Now().UnixNano())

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
		err := serveStdio(inR, outW)
		_ = outW.Close()
		srvDone <- err
	}()

	// 1. Seed busySess and start a slow call on it.
	busyReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"sessionId":%s,"code":"globalThis.marker = 'before'; sh.run('sleep 0.3'); print('busy-done')"}}}`+"\n", mustJSON(tmp), mustJSON(busySess))
	if _, err := inW.WriteString(busyReq); err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)

	// 2. Issue resetSession=true on busySess, then immediately call unrelated otherSess.
	resetReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"sessionId":%s,"resetSession":true,"code":"print('marker=' + typeof globalThis.marker)"}}}`+"\n", mustJSON(tmp), mustJSON(busySess))
	otherReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"sessionId":%s,"code":"print('other-ok')"}}}`+"\n", mustJSON(tmp), mustJSON(otherSess))

	if _, err := inW.WriteString(resetReq); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)

	tOther := time.Now()
	if _, err := inW.WriteString(otherReq); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()

	var order []string
	elapsed := make(map[string]time.Duration)
	rawByID := make(map[string]string)

	scanner := bufio.NewScanner(outR)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		var resp rpcResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		id := string(resp.ID)
		order = append(order, id)
		elapsed[id] = time.Since(tOther)
		rawByID[id] = line
	}
	_ = outR.Close()
	_ = inR.Close()
	if err := <-srvDone; err != nil {
		t.Fatalf("serveStdio error: %v", err)
	}

	if len(order) != 3 {
		t.Fatalf("expected 3 responses, got %d (%v)", len(order), order)
	}
	if order[0] != "3" {
		t.Fatalf("expected unrelated session (id=3) to finish first, got order %v (elapsed=%v)", order, elapsed)
	}
	if elapsed["3"] >= 150*time.Millisecond {
		t.Fatalf("expected unrelated session to complete without waiting for busy session reset, got %v", elapsed["3"])
	}
	if !strings.Contains(rawByID["2"], "marker=undefined") {
		t.Fatalf("expected resetSession=true to clear prior VM state, got: %s", rawByID["2"])
	}
	if !strings.Contains(rawByID["3"], "other-ok") {
		t.Fatalf("unexpected other session response: %s", rawByID["3"])
	}
}

type failingWriter struct {
	mu          sync.Mutex
	failAfter   int
	writes      int
	err         error
	buf         bytes.Buffer
	failedCalls int
}

func (fw *failingWriter) Write(p []byte) (int, error) {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	fw.writes++
	if fw.writes > fw.failAfter {
		fw.failedCalls++
		return 0, fw.err
	}
	return fw.buf.Write(p)
}

func TestStdioFatalWriteErrorDrainsAndReturnsFirstError(t *testing.T) {
	t.Cleanup(func() { setServerDefaultCwd("") })
	tmp := t.TempDir()

	errBoom := errors.New("broken stdout pipe")
	fw := &failingWriter{failAfter: 1, err: errBoom}

	var reqs []string
	reqs = append(reqs, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	reqs = append(reqs, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	for id := 3; id <= 10; id++ {
		reqs = append(reqs, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"code":"sh.run('sleep 0.05'); print('ok')"}}}`, id, mustJSON(tmp)))
	}

	err := serveStdio(strings.NewReader(strings.Join(reqs, "\n")+"\n"), fw)
	if !errors.Is(err, errBoom) {
		t.Fatalf("expected %v, got %v", errBoom, err)
	}
	if fw.failedCalls != 1 {
		t.Fatalf("expected writer to stop attempting writes after first fatal error, got %d failed write attempts", fw.failedCalls)
	}
}

func TestResolveStdioWorkers(t *testing.T) {
	cases := []struct {
		name    string
		flagVal int
		flagSet bool
		envVal  string
		want    int
		wantErr bool
	}{
		{name: "default", want: defaultStdioWorkers},
		{name: "env_overrides_default", envVal: "4", want: 4},
		{name: "flag_overrides_env", flagVal: 12, flagSet: true, envVal: "4", want: 12},
		{name: "invalid_flag_zero", flagVal: 0, flagSet: true, wantErr: true},
		{name: "invalid_flag_neg", flagVal: -2, flagSet: true, wantErr: true},
		{name: "invalid_env_zero", envVal: "0", wantErr: true},
		{name: "invalid_env_non_int", envVal: "fast", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveStdioWorkers(tc.flagVal, tc.flagSet, tc.envVal)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %d", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
}

func BenchmarkStdioHOLPingAndRead(b *testing.B) {
	tmp := b.TempDir()
	mustWriteFile(b, filepath.Join(tmp, "hello.txt"), "hello world\n")
	b.Cleanup(func() { setServerDefaultCwd("") })

	var totalPingMs, totalReadMs float64

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		inR, inW, err := os.Pipe()
		if err != nil {
			b.Fatal(err)
		}
		outR, outW, err := os.Pipe()
		if err != nil {
			b.Fatal(err)
		}

		srvDone := make(chan error, 1)
		go func() {
			srvDone <- serveStdio(inR, outW)
			_ = outW.Close()
		}()

		slowReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"code":"sh.run('sleep 0.3'); print('done')"}}}`+"\n", mustJSON(tmp))
		pingReq := `{"jsonrpc":"2.0","id":2,"method":"ping"}` + "\n"
		readReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%s,"code":"fs.read('hello.txt')"}}}`+"\n", mustJSON(tmp))

		if _, err := inW.WriteString(slowReq); err != nil {
			b.Fatal(err)
		}
		time.Sleep(15 * time.Millisecond)

		tFast := time.Now()
		if _, err := inW.WriteString(pingReq + readReq); err != nil {
			b.Fatal(err)
		}
		_ = inW.Close()

		var pingDur, readDur time.Duration
		scanner := bufio.NewScanner(outR)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		seen := 0
		for scanner.Scan() {
			var resp rpcResponse
			if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
				b.Fatalf("invalid json: %v", err)
			}
			switch string(resp.ID) {
			case "2":
				pingDur = time.Since(tFast)
			case "3":
				readDur = time.Since(tFast)
			}
			seen++
		}
		_ = outR.Close()
		_ = inR.Close()
		if err := <-srvDone; err != nil {
			b.Fatalf("serveStdio error: %v", err)
		}
		if seen != 3 {
			b.Fatalf("expected 3 responses, got %d", seen)
		}

		totalPingMs += float64(pingDur.Microseconds()) / 1000.0
		totalReadMs += float64(readDur.Microseconds()) / 1000.0
	}
	b.ReportMetric(totalPingMs/float64(b.N), "ping_ms/op")
	b.ReportMetric(totalReadMs/float64(b.N), "code_read_ms/op")
}

func BenchmarkStdioBatch4x150ms(b *testing.B) {
	tmp := b.TempDir()
	b.Cleanup(func() { setServerDefaultCwd("") })

	var totalWallMs float64

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		inR, inW, err := os.Pipe()
		if err != nil {
			b.Fatal(err)
		}
		outR, outW, err := os.Pipe()
		if err != nil {
			b.Fatal(err)
		}

		srvDone := make(chan error, 1)
		go func() {
			srvDone <- serveStdio(inR, outW)
			_ = outW.Close()
		}()

		start := time.Now()
		for id := 1; id <= 4; id++ {
			req := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"code":"sh.run('sleep 0.15'); print('done-%d')"}}}`+"\n", id, mustJSON(tmp), id)
			if _, err := inW.WriteString(req); err != nil {
				b.Fatal(err)
			}
		}
		_ = inW.Close()

		scanner := bufio.NewScanner(outR)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		seen := 0
		for scanner.Scan() {
			var resp rpcResponse
			if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
				b.Fatalf("invalid json: %v", err)
			}
			seen++
		}
		wall := time.Since(start)
		_ = outR.Close()
		_ = inR.Close()
		if err := <-srvDone; err != nil {
			b.Fatalf("serveStdio error: %v", err)
		}
		if seen != 4 {
			b.Fatalf("expected 4 responses, got %d", seen)
		}
		totalWallMs += float64(wall.Microseconds()) / 1000.0
	}
	b.ReportMetric(totalWallMs/float64(b.N), "batch_wall_ms/op")
}

func TestStdioPingDoesNotStallBehindMultipleSlowRequestsWithOneWorker(t *testing.T) {
	t.Cleanup(func() { setServerDefaultCwd("") })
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

	// Send 3 slow code_exec requests to a 1-worker pool so 1 runs and 2 sit in the bounded queue.
	for id := 1; id <= 3; id++ {
		req := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"code":"sh.run('sleep 0.15'); print('slow-%d')"}}}`+"\n", id, mustJSON(tmp), id)
		if _, err := inW.WriteString(req); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(20 * time.Millisecond)

	tPing := time.Now()
	if _, err := inW.WriteString(`{"jsonrpc":"2.0","id":4,"method":"ping"}` + "\n"); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()

	var order []string
	var pingDur time.Duration
	rawByID := make(map[string]string)

	scanner := bufio.NewScanner(outR)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		var resp rpcResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		id := string(resp.ID)
		order = append(order, id)
		rawByID[id] = line
		if id == "4" {
			pingDur = time.Since(tPing)
		}
	}
	_ = outR.Close()
	_ = inR.Close()
	if err := <-srvDone; err != nil {
		t.Fatalf("serveStdioWithWorkers error: %v", err)
	}

	if len(order) != 4 {
		t.Fatalf("expected 4 responses, got %d (%v)", len(order), order)
	}
	if order[0] != "4" {
		t.Fatalf("expected ping (id=4) to complete first ahead of 3 slow requests, got order %v (pingDur=%v)", order, pingDur)
	}
	if pingDur >= 20*time.Millisecond {
		t.Fatalf("expected ping to complete under 20ms, got %v", pingDur)
	}
	for id := 1; id <= 3; id++ {
		line := rawByID[strconv.Itoa(id)]
		if strings.Contains(line, `"isError":true`) || !strings.Contains(line, fmt.Sprintf("slow-%d", id)) {
			t.Fatalf("unexpected response for slow id=%d: %s", id, line)
		}
	}
}

type blockingWriter struct {
	delay   time.Duration
	started chan struct{}
	err     error
	mu      sync.Mutex
	calls   int
}

func (bw *blockingWriter) Write(p []byte) (int, error) {
	bw.mu.Lock()
	bw.calls++
	callNum := bw.calls
	bw.mu.Unlock()
	if callNum == 1 && bw.started != nil {
		close(bw.started)
	}
	time.Sleep(bw.delay)
	if bw.err != nil {
		return 0, bw.err
	}
	return len(p), nil
}

func TestSyncResponseWriterErrLockFreeDuringSlowWrite(t *testing.T) {
	bw := &blockingWriter{
		delay:   80 * time.Millisecond,
		started: make(chan struct{}),
	}
	sw := newSyncResponseWriter(bw)

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- sw.Write(&rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("1"),
			Result:  map[string]any{"ok": true},
		})
	}()

	<-bw.started
	t0 := time.Now()
	err := sw.Err()
	dur := time.Since(t0)

	if err != nil {
		t.Fatalf("expected nil Err() during in-flight write, got %v", err)
	}
	if dur >= 1*time.Millisecond {
		t.Fatalf("expected lock-free Err() under 1ms during 80ms write, got %v", dur)
	}
	if writeErr := <-writeDone; writeErr != nil {
		t.Fatalf("unexpected write error: %v", writeErr)
	}

	// Verify fatal error is stored atomically and subsequent writes do not hit the underlying writer.
	errBoom := errors.New("broken pipe")
	bwErr := &blockingWriter{
		delay:   80 * time.Millisecond,
		started: make(chan struct{}),
		err:     errBoom,
	}
	swErr := newSyncResponseWriter(bwErr)
	writeDone2 := make(chan error, 1)
	go func() {
		writeDone2 <- swErr.Write(&rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("2"), Result: map[string]any{}})
	}()

	<-bwErr.started
	t1 := time.Now()
	_ = swErr.Err()
	if dur2 := time.Since(t1); dur2 >= 1*time.Millisecond {
		t.Fatalf("expected lock-free Err() under 1ms during failing 80ms write, got %v", dur2)
	}
	if got := <-writeDone2; !errors.Is(got, errBoom) {
		t.Fatalf("expected %v, got %v", errBoom, got)
	}
	if got := swErr.Err(); !errors.Is(got, errBoom) {
		t.Fatalf("expected stored %v from Err(), got %v", errBoom, got)
	}
	if got := swErr.Write(&rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("3"), Result: map[string]any{}}); !errors.Is(got, errBoom) {
		t.Fatalf("expected subsequent Write to return %v, got %v", errBoom, got)
	}
	bwErr.mu.Lock()
	calls := bwErr.calls
	bwErr.mu.Unlock()
	if calls != 1 {
		t.Fatalf("expected underlying writer to be called once, got %d", calls)
	}
}

func TestStdioBoundedQueueOverflowReturnsBusyWithoutStallingPing(t *testing.T) {
	t.Cleanup(func() { setServerDefaultCwd("") })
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

	// 1. Occupy the single worker with a slow code_exec.
	slowReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"code":"sh.run('sleep 0.2'); print('slow-1')"}}}`+"\n", mustJSON(tmp))
	if _, err := inW.WriteString(slowReq); err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)

	// 2. Fill the entire bounded queue (capacity = stdioQueueCapacity(1)).
	qCap := stdioQueueCapacity(1)
	var batch strings.Builder
	for i := 0; i < qCap; i++ {
		id := 2 + i
		fmt.Fprintf(&batch, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"code":"print('q-%d')"}}}`+"\n", id, mustJSON(tmp), id)
	}
	// 3. Exceed the bounded queue by 1 request, then immediately send ping.
	overflowID := 2 + qCap
	pingID := overflowID + 1
	fmt.Fprintf(&batch, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"code":"print('overflow')"}}}`+"\n", overflowID, mustJSON(tmp))

	if _, err := inW.WriteString(batch.String()); err != nil {
		t.Fatal(err)
	}

	tPing := time.Now()
	if _, err := fmt.Fprintf(inW, `{"jsonrpc":"2.0","id":%d,"method":"ping"}`+"\n", pingID); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()

	var (
		seen         int
		overflowResp *rpcResponse
		pingResp     *rpcResponse
		pingDur      time.Duration
	)
	overflowIDStr := strconv.Itoa(overflowID)
	pingIDStr := strconv.Itoa(pingID)

	scanner := bufio.NewScanner(outR)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		var resp rpcResponse
		if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
			t.Fatalf("invalid json: %v", err)
		}
		seen++
		switch string(resp.ID) {
		case overflowIDStr:
			r := resp
			overflowResp = &r
		case pingIDStr:
			r := resp
			pingResp = &r
			pingDur = time.Since(tPing)
		}
	}
	_ = outR.Close()
	_ = inR.Close()
	if err := <-srvDone; err != nil {
		t.Fatalf("serveStdioWithWorkers error: %v", err)
	}

	wantTotal := 1 + qCap + 2
	if seen != wantTotal {
		t.Fatalf("expected %d responses (1 slow + %d queued + 1 busy + 1 ping), got %d", wantTotal, qCap, seen)
	}
	if overflowResp == nil || overflowResp.Error == nil {
		t.Fatalf("expected -32000 busy error for overflow id=%d, got %+v", overflowID, overflowResp)
	}
	if overflowResp.Error.Code != -32000 {
		t.Fatalf("expected error code -32000 for overflow request, got %d (%s)", overflowResp.Error.Code, overflowResp.Error.Message)
	}
	if pingResp == nil || pingResp.Error != nil {
		t.Fatalf("expected successful ping response for id=%d, got %+v", pingID, pingResp)
	}
	if pingDur >= 20*time.Millisecond {
		t.Fatalf("expected ping to complete under 20ms despite full queue, got %v", pingDur)
	}
}

func TestDecodeRPCJobSinglePassAndFallbackEdgeCases(t *testing.T) {
	t.Cleanup(func() {
		setConfiguredRoot("")
		setServerDefaultCwd("")
		setServerReadDefaultCwd("")
	})
	tmp := t.TempDir()
	mustWriteFile(t, filepath.Join(tmp, "sample.txt"), "hello-single-pass")

	t.Run("single_pass_owned_values_survive_buffer_mutation", func(t *testing.T) {
		line := []byte(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":"req-1","method":"tools/call","params":{"name":"code_exec","arguments":{"cwd":%s,"code":"print(vars.k)","vars":{"k":"val"},"files":{"a.txt":"body"},"timeoutMs":1234,"dryRun":true}}}`,
			mustJSON(tmp),
		))
		job, dispatch, err := decodeRPCJob(line)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !dispatch {
			t.Fatalf("expected dispatch=true")
		}
		if !job.hasExecReq {
			t.Fatalf("expected hasExecReq=true on single-pass decode")
		}
		if len(job.toolParams.Arguments) != 0 {
			t.Fatalf("expected no raw Arguments copy on single-pass decode, got %d bytes", len(job.toolParams.Arguments))
		}
		// Mutate the input line buffer in-place to simulate bufio.Scanner buffer reuse.
		for i := range line {
			line[i] = 'X'
		}
		if string(job.req.ID) != `"req-1"` {
			t.Fatalf("req.ID corrupted after buffer mutation: %q", string(job.req.ID))
		}
		if job.req.Method != "tools/call" || job.toolParams.Name != "code_exec" {
			t.Fatalf("unexpected method/name after mutation: %q / %q", job.req.Method, job.toolParams.Name)
		}
		if job.execReq.Cwd != tmp || job.execReq.Code != "print(vars.k)" || job.execReq.TimeoutMs != 1234 || !job.execReq.DryRun {
			t.Fatalf("unexpected execReq after mutation: %+v", job.execReq)
		}
		if job.execReq.Vars["k"] != "val" || job.execReq.Files["a.txt"] != "body" {
			t.Fatalf("unexpected vars/files after mutation: vars=%+v files=%+v", job.execReq.Vars, job.execReq.Files)
		}
	})

	t.Run("reversed_key_order", func(t *testing.T) {
		line := []byte(fmt.Sprintf(
			`{"params":{"arguments":{"code":"fs.read('sample.txt')","cwd":%s},"name":"code_read"},"method":"tools/call","id":42,"jsonrpc":"2.0"}`,
			mustJSON(tmp),
		))
		job, dispatch, err := decodeRPCJob(line)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !dispatch || !job.hasExecReq {
			t.Fatalf("expected dispatch=true and hasExecReq=true, got dispatch=%v hasExecReq=%v", dispatch, job.hasExecReq)
		}
		resp := handleRPCJob(job)
		if resp == nil || resp.Error != nil {
			t.Fatalf("expected success response, got %+v", resp)
		}
		resMap := resp.Result.(map[string]any)
		if resMap["isError"] != false {
			t.Fatalf("expected isError=false, got %+v", resMap)
		}
		text := resMap["content"].([]map[string]any)[0]["text"].(string)
		if !strings.Contains(text, "hello-single-pass") {
			t.Fatalf("expected sample.txt content, got %s", text)
		}
	})

	t.Run("null_and_omitted_arguments", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			line string
		}{
			{"null_arguments", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_read","arguments":null}}`},
			{"omitted_arguments", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"code_exec"}}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				job, dispatch, err := decodeRPCJob([]byte(tc.line))
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !dispatch || !job.hasExecReq {
					t.Fatalf("expected dispatch=true and hasExecReq=true, got dispatch=%v hasExecReq=%v", dispatch, job.hasExecReq)
				}
				resp := handleRPCJob(job)
				if resp == nil || resp.Error != nil {
					t.Fatalf("expected non-RPC-error response, got %+v", resp)
				}
			})
		}
	})

	t.Run("read_only_overrides_enforced_on_single_pass", func(t *testing.T) {
		line := []byte(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"code_read","arguments":{"cwd":%s,"dryRun":true,"allowShell":true,"readOnly":false,"code":"({ hasSh: typeof sh !== 'undefined', hasWrite: typeof fs.write !== 'undefined' })"}}}`,
			mustJSON(tmp),
		))
		job, dispatch, err := decodeRPCJob(line)
		if err != nil || !dispatch || !job.hasExecReq {
			t.Fatalf("expected single-pass dispatch, got err=%v dispatch=%v hasExecReq=%v", err, dispatch, job.hasExecReq)
		}
		resp := handleRPCJob(job)
		if resp == nil || resp.Error != nil {
			t.Fatalf("unexpected RPC error: %+v", resp)
		}
		text := resp.Result.(map[string]any)["content"].([]map[string]any)[0]["text"].(string)
		if !strings.Contains(text, `"hasSh":false`) || !strings.Contains(text, `"hasWrite":false`) {
			t.Fatalf("expected read-only bindings enforced, got %s", text)
		}
	})

	t.Run("code_exec_ignores_read_only_true_on_single_pass_and_fallback", func(t *testing.T) {
		argsJSON := fmt.Sprintf(
			`{"cwd":%s,"readOnly":true,"code":"({ hasSh: typeof sh !== 'undefined', hasWrite: typeof fs.write !== 'undefined' })"}`,
			mustJSON(tmp),
		)

		// Single-pass decode path (decodeRPCJob -> handleRPCJob).
		line := []byte(fmt.Sprintf(
			`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"code_exec","arguments":%s}}`,
			argsJSON,
		))
		job, dispatch, err := decodeRPCJob(line)
		if err != nil || !dispatch || !job.hasExecReq {
			t.Fatalf("expected single-pass dispatch, got err=%v dispatch=%v hasExecReq=%v", err, dispatch, job.hasExecReq)
		}
		if job.execReq.ReadOnly {
			t.Fatalf("expected single-pass decode to ignore readOnly=true on ExecRequest")
		}
		resp := handleRPCJob(job)
		if resp == nil || resp.Error != nil {
			t.Fatalf("unexpected RPC error on single-pass code_exec: %+v", resp)
		}
		resMap := resp.Result.(map[string]any)
		if resMap["isError"] != false {
			t.Fatalf("expected isError=false on single-pass code_exec, got %+v", resMap)
		}
		text := resMap["content"].([]map[string]any)[0]["text"].(string)
		if !strings.Contains(text, `"hasSh":true`) || !strings.Contains(text, `"hasWrite":true`) {
			t.Fatalf("expected read-write bindings on single-pass code_exec, got %s", text)
		}

		// Fallback decode path (handleCodeToolCall).
		fbResp := handleCodeToolCall(json.RawMessage(`9`), json.RawMessage(argsJSON), false)
		if fbResp == nil || fbResp.Error != nil {
			t.Fatalf("unexpected RPC error on fallback code_exec: %+v", fbResp)
		}
		fbResMap := fbResp.Result.(map[string]any)
		if fbResMap["isError"] != false {
			t.Fatalf("expected isError=false on fallback code_exec, got %+v", fbResMap)
		}
		fbText := fbResMap["content"].([]map[string]any)[0]["text"].(string)
		if !strings.Contains(fbText, `"hasSh":true`) || !strings.Contains(fbText, `"hasWrite":true`) {
			t.Fatalf("expected read-write bindings on fallback code_exec, got %s", fbText)
		}
	})

	t.Run("code_exec_with_read_only_true_isolated_from_code_read_session", func(t *testing.T) {
		sid := fmt.Sprintf("ro-iso-%d", time.Now().UnixNano())
		callTool := func(id int, toolName, args string) string {
			t.Helper()
			line := []byte(fmt.Sprintf(
				`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%s,"arguments":%s}}`,
				id, mustJSON(toolName), args,
			))
			job, dispatch, err := decodeRPCJob(line)
			if err != nil || !dispatch || !job.hasExecReq {
				t.Fatalf("expected single-pass dispatch for %s, got err=%v dispatch=%v hasExecReq=%v", toolName, err, dispatch, job.hasExecReq)
			}
			resp := handleRPCJob(job)
			if resp == nil || resp.Error != nil {
				t.Fatalf("unexpected RPC error for %s: %+v", toolName, resp)
			}
			resMap := resp.Result.(map[string]any)
			if resMap["isError"] != false {
				t.Fatalf("expected isError=false for %s, got %+v", toolName, resMap)
			}
			return resMap["content"].([]map[string]any)[0]["text"].(string)
		}

		// 1. Seed a persistent global in the code_read (ro:) VM session.
		callTool(10, "code_read", fmt.Sprintf(
			`{"cwd":%s,"sessionId":%s,"code":"globalThis.__roSentinel = 'from-code-read'; globalThis.__roSentinel"}`,
			mustJSON(tmp), mustJSON(sid),
		))

		// 2. Call code_exec with readOnly=true and the same sessionId; it must use the RW pool
		// and must not see the code_read session global.
		execText := callTool(11, "code_exec", fmt.Sprintf(
			`{"cwd":%s,"sessionId":%s,"readOnly":true,"code":"globalThis.__rwSentinel = 'from-code-exec'; ({ roType: typeof globalThis.__roSentinel, rwVal: globalThis.__rwSentinel, hasWrite: typeof fs.write !== 'undefined', hasSh: typeof sh !== 'undefined' })"}`,
			mustJSON(tmp), mustJSON(sid),
		))
		if !strings.Contains(execText, `"roType":"undefined"`) ||
			!strings.Contains(execText, `"rwVal":"from-code-exec"`) ||
			!strings.Contains(execText, `"hasWrite":true`) ||
			!strings.Contains(execText, `"hasSh":true`) {
			t.Fatalf("expected isolated read-write session for code_exec with readOnly=true, got %s", execText)
		}

		// 3. Resetting via code_exec with readOnly=true must reset only the RW session, not the ro: session.
		resetText := callTool(12, "code_exec", fmt.Sprintf(
			`{"cwd":%s,"sessionId":%s,"readOnly":true,"resetSession":true,"code":"({ rwType: typeof globalThis.__rwSentinel })"}`,
			mustJSON(tmp), mustJSON(sid),
		))
		if !strings.Contains(resetText, `"rwType":"undefined"`) {
			t.Fatalf("expected code_exec resetSession to reset RW session, got %s", resetText)
		}

		// 4. Verify the code_read (ro:) session global is still intact and never saw __rwSentinel.
		readText := callTool(13, "code_read", fmt.Sprintf(
			`{"cwd":%s,"sessionId":%s,"code":"({ roVal: globalThis.__roSentinel, rwType: typeof globalThis.__rwSentinel })"}`,
			mustJSON(tmp), mustJSON(sid),
		))
		if !strings.Contains(readText, `"roVal":"from-code-read"`) || !strings.Contains(readText, `"rwType":"undefined"`) {
			t.Fatalf("expected code_read session global to remain intact and isolated, got %s", readText)
		}
	})

	t.Run("error_codes_and_fallback_classification", func(t *testing.T) {
		cases := []struct {
			name        string
			line        string
			wantCode    int
			wantMsgPart string
		}{
			{
				name:        "syntax_error",
				line:        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{bad`,
				wantCode:    -32700,
				wantMsgPart: "parse error:",
			},
			{
				name:        "top_level_type_error",
				line:        `{"jsonrpc":"2.0","id":2,"method":123}`,
				wantCode:    -32700,
				wantMsgPart: "parse error:",
			},
			{
				name:        "omitted_params",
				line:        `{"jsonrpc":"2.0","id":3,"method":"tools/call"}`,
				wantCode:    -32602,
				wantMsgPart: "invalid params:",
			},
			{
				name:        "non_object_params",
				line:        `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":[1,2,3]}`,
				wantCode:    -32602,
				wantMsgPart: "invalid params:",
			},
			{
				name:        "null_params",
				line:        `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":null}`,
				wantCode:    -32601,
				wantMsgPart: "unknown tool:",
			},
			{
				name:        "unknown_tool_with_mismatched_arguments_type",
				line:        `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"no_such_tool","arguments":{"code":12345}}}`,
				wantCode:    -32601,
				wantMsgPart: "unknown tool: no_such_tool",
			},
			{
				name:        "unknown_tool_with_scalar_arguments",
				line:        `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"other_tool","arguments":"not-an-object"}}`,
				wantCode:    -32601,
				wantMsgPart: "unknown tool: other_tool",
			},
			{
				name:        "invalid_exec_request_field_type",
				line:        `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"code_exec","arguments":{"code":12345}}}`,
				wantCode:    -32602,
				wantMsgPart: "invalid arguments:",
			},
			{
				name:        "non_object_arguments_for_code_read",
				line:        `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"code_read","arguments":[1,2]}}`,
				wantCode:    -32602,
				wantMsgPart: "invalid arguments:",
			},
			{
				name:        "invalid_params_name_type",
				line:        `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":999,"arguments":{}}}`,
				wantCode:    -32602,
				wantMsgPart: "invalid params:",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var out bytes.Buffer
				if err := serveStdio(strings.NewReader(tc.line+"\n"), &out); err != nil {
					t.Fatalf("serveStdio error: %v", err)
				}
				var resp rpcResponse
				if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
					t.Fatalf("invalid response JSON %q: %v", out.String(), err)
				}
				if resp.Error == nil {
					t.Fatalf("expected error code %d, got success: %+v", tc.wantCode, resp)
				}
				if resp.Error.Code != tc.wantCode || !strings.Contains(resp.Error.Message, tc.wantMsgPart) {
					t.Fatalf("expected code=%d msg containing %q, got code=%d msg=%q",
						tc.wantCode, tc.wantMsgPart, resp.Error.Code, resp.Error.Message)
				}
			})
		}
	})
}

func benchmarkStdioDecodeAndRoute(b *testing.B, payloadBytes int) {
	codePayload := strings.Repeat("x", payloadBytes)
	line := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_exec","arguments":{"code":%s}}}`+"\n", mustJSON(codePayload)))

	b.ReportAllocs()
	b.SetBytes(int64(len(line)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		trimmed := bytes.TrimSpace(line)
		job, dispatch, err := decodeRPCJob(trimmed)
		if err != nil {
			b.Fatal(err)
		}
		if !dispatch {
			b.Fatal("expected dispatch=true")
		}
		var execReq ExecRequest
		if job.hasExecReq {
			execReq = job.execReq
		} else if err := json.Unmarshal(job.toolParams.Arguments, &execReq); err != nil {
			b.Fatal(err)
		}
		if len(execReq.Code) != payloadBytes {
			b.Fatalf("unexpected code length: %d", len(execReq.Code))
		}
	}
}

func BenchmarkStdioDecodeAndRoute_64KB(b *testing.B) {
	benchmarkStdioDecodeAndRoute(b, 64*1024)
}

func BenchmarkStdioDecodeAndRoute_512KB(b *testing.B) {
	benchmarkStdioDecodeAndRoute(b, 512*1024)
}

