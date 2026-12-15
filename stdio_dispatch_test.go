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
	if err := os.WriteFile(filepath.Join(tmp, "note.txt"), []byte("fast-read-ok\n"), 0644); err != nil {
		t.Fatal(err)
	}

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
	if err := os.WriteFile(filepath.Join(tmp, "f.txt"), []byte("payload\n"), 0644); err != nil {
		t.Fatal(err)
	}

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
	if err := os.WriteFile(filepath.Join(tmp, "hello.txt"), []byte("hello world\n"), 0644); err != nil {
		b.Fatal(err)
	}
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
