//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func setupFIFOWorkspace(t *testing.T) (wsDir, fifoPath, regularPath string) {
	t.Helper()
	wsDir = t.TempDir()
	fifoPath = filepath.Join(wsDir, "fifo.txt")
	if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
		t.Skipf("mkfifo not supported: %v", err)
	}
	regularPath = filepath.Join(wsDir, "hello.txt")
	if err := os.WriteFile(regularPath, []byte("hello world\nsecond line\n"), 0644); err != nil {
		t.Fatalf("write regular file: %v", err)
	}
	// Symlink pointing to the FIFO to verify symlink-to-FIFO handling as well.
	if err := os.Symlink(fifoPath, filepath.Join(wsDir, "fifo_link.txt")); err != nil {
		t.Fatalf("symlink to fifo: %v", err)
	}
	// Valid symlink pointing to the regular file to ensure regular symlinks keep working.
	if err := os.Symlink(regularPath, filepath.Join(wsDir, "hello_link.txt")); err != nil {
		t.Fatalf("symlink to regular: %v", err)
	}
	return wsDir, fifoPath, regularPath
}

func TestOpenRegularFileReadOnlyAndDirectReadersRejectFIFO(t *testing.T) {
	wsDir, fifoPath, regularPath := setupFIFOWorkspace(t)
	realRoot, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	realFifo := filepath.Join(realRoot, "fifo.txt")
	realRegular := filepath.Join(realRoot, "hello.txt")

	sb := &sandbox{
		root:            wsDir,
		realRoot:        realRoot,
		ctx:             context.Background(),
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}

	// readDiskFileBoundedInto rejects FIFO immediately without blocking.
	start := time.Now()
	if _, err := sb.readDiskFileBoundedInto(realFifo, nil, 0); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("readDiskFileBoundedInto(fifo): expected non-regular error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("readDiskFileBoundedInto(fifo) took too long: %v", elapsed)
	}

	// readFileLineRange rejects FIFO immediately (both normal range and inverted range).
	start = time.Now()
	if _, _, err := sb.readFileLineRange(realFifo, 1, 2, true, lineRangePlain); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("readFileLineRange(fifo, 1, 2): expected non-regular error, got %v", err)
	}
	if _, _, err := sb.readFileLineRange(realFifo, 5, 2, true, lineRangePlain); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("readFileLineRange(fifo, 5, 2): expected non-regular error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("readFileLineRange(fifo) took too long: %v", elapsed)
	}

	// Regular file still works through both paths.
	data, err := sb.readDiskFileBoundedInto(realRegular, nil, 0)
	if err != nil || string(data) != "hello world\nsecond line\n" {
		t.Fatalf("readDiskFileBoundedInto(regular): got %q err=%v", string(data), err)
	}
	gotText, lineCount, err := sb.readFileLineRange(realRegular, 1, 1, true, lineRangePlain)
	if err != nil || lineCount != 1 || gotText != "hello world" {
		t.Fatalf("readFileLineRange(regular): got (%d, %q) err=%v", lineCount, gotText, err)
	}

	// Directory error message is preserved.
	if _, err := sb.readDiskFileBoundedInto(realRoot, nil, 0); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("readDiskFileBoundedInto(dir): expected is a directory, got %v", err)
	}
	if _, _, err := sb.readFileLineRange(realRoot, 5, 2, true, lineRangePlain); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("readFileLineRange(dir): expected is a directory, got %v", err)
	}
	_ = fifoPath
	_ = regularPath
}

func TestWalkEntriesSkipsFIFO(t *testing.T) {
	wsDir, _, _ := setupFIFOWorkspace(t)
	realRoot, err := filepath.EvalSymlinks(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	sb := &sandbox{
		root:     wsDir,
		realRoot: realRoot,
		ctx:      context.Background(),
	}

	// Wildcard walk skips fifo.txt and fifo_link.txt, but includes hello.txt and hello_link.txt.
	entries, _, err := sb.walkEntries("**/*", 100, nil)
	if err != nil {
		t.Fatalf("walkEntries wildcard error: %v", err)
	}
	seen := make(map[string]bool)
	for _, e := range entries {
		seen[e.rel] = true
	}
	if seen["fifo.txt"] || seen["fifo_link.txt"] {
		t.Fatalf("walkEntries wildcard should skip FIFOs, got: %v", seen)
	}
	if !seen["hello.txt"] || !seen["hello_link.txt"] {
		t.Fatalf("walkEntries wildcard should include regular files and valid symlinks, got: %v", seen)
	}

	// Literal-path fast path skips fifo.txt and fifo_link.txt.
	for _, lit := range []string{"fifo.txt", "fifo_link.txt"} {
		litEntries, _, err := sb.walkEntries(lit, 100, nil)
		if err != nil {
			t.Fatalf("walkEntries(%q) error: %v", lit, err)
		}
		if len(litEntries) != 0 {
			t.Fatalf("walkEntries(%q) should skip FIFO, got %+v", lit, litEntries)
		}
	}

	// Literal-path fast path still includes regular file and symlink to regular file.
	for _, lit := range []string{"hello.txt", "hello_link.txt"} {
		litEntries, _, err := sb.walkEntries(lit, 100, nil)
		if err != nil {
			t.Fatalf("walkEntries(%q) error: %v", lit, err)
		}
		if len(litEntries) != 1 || litEntries[0].rel != lit {
			t.Fatalf("walkEntries(%q) expected 1 entry, got %+v", lit, litEntries)
		}
	}
}

func TestSandboxFSAndZipAPIsWithFIFO(t *testing.T) {
	wsDir, _, _ := setupFIFOWorkspace(t)

	for _, mode := range []struct {
		name     string
		readOnly bool
	}{
		{name: "code_read", readOnly: true},
		{name: "code_exec", readOnly: false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			// Direct FIFO reads and zip operations must fail promptly with non-regular file error.
			errCases := []struct {
				name string
				code string
			}{
				{name: "fs.read", code: `fs.read("fifo.txt")`},
				{name: "fs.read_symlink", code: `fs.read("fifo_link.txt")`},
				{name: "fs.readLines", code: `fs.readLines("fifo.txt", 1, 2)`},
				{name: "fs.readLines_symlink", code: `fs.readLines("fifo_link.txt", 1, 2)`},
				{name: "zip.list", code: `zip.list("fifo.txt")`},
				{name: "zip.read", code: `zip.read("fifo.txt", "a.txt")`},
				{name: "zip.grep", code: `zip.grep("fifo.txt", "hello")`},
			}
			for _, tc := range errCases {
				t.Run(tc.name, func(t *testing.T) {
					start := time.Now()
					res := runCodeExec(ExecRequest{
						Cwd:       wsDir,
						ReadOnly:  mode.readOnly,
						TimeoutMs: 200,
						Code:      tc.code,
					})
					elapsed := time.Since(start)
					if res.Error == "" {
						t.Fatalf("%s: expected error on FIFO, got result %#v", tc.name, res.Result)
					}
					if !strings.Contains(res.Error, "not a regular file") {
						t.Fatalf("%s: expected 'not a regular file' error, got %q", tc.name, res.Error)
					}
					if elapsed > 200*time.Millisecond {
						t.Fatalf("%s: expected prompt return (<200ms), took %v", tc.name, elapsed)
					}
				})
			}

			// fs.stat on FIFO returns metadata without lines and does not block.
			t.Run("fs.stat", func(t *testing.T) {
				start := time.Now()
				res := runCodeExec(ExecRequest{
					Cwd:       wsDir,
					ReadOnly:  mode.readOnly,
					TimeoutMs: 200,
					Code: `
						var fifoStat = fs.stat("fifo.txt");
						var regStat = fs.stat("hello.txt");
						var linkStat = fs.stat("hello_link.txt");
						({
							fifoExists: fifoStat.exists,
							fifoIsDir: fifoStat.isDir,
							fifoHasLines: Object.prototype.hasOwnProperty.call(fifoStat, "lines"),
							regLines: regStat.lines,
							linkLines: linkStat.lines
						});
					`,
				})
				if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
					t.Fatalf("fs.stat took too long: %v", elapsed)
				}
				if res.Error != "" {
					t.Fatalf("fs.stat unexpected error: %s", res.Error)
				}
				raw, _ := json.Marshal(res.Result)
				var got struct {
					FIFOExists   bool `json:"fifoExists"`
					FIFOIsDir    bool `json:"fifoIsDir"`
					FIFOHasLines bool `json:"fifoHasLines"`
					RegLines     int  `json:"regLines"`
					LinkLines    int  `json:"linkLines"`
				}
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatalf("unmarshal stat result: %v", err)
				}
				if !got.FIFOExists || got.FIFOIsDir || got.FIFOHasLines {
					t.Fatalf("unexpected FIFO stat: %+v", got)
				}
				if got.RegLines != 3 || got.LinkLines != 3 {
					t.Fatalf("expected regular file and symlink line count 3, got %+v", got)
				}
			})

			// fs.grep and fs.glob skip FIFO and return matches from regular files.
			t.Run("fs.grep_and_glob", func(t *testing.T) {
				start := time.Now()
				res := runCodeExec(ExecRequest{
					Cwd:       wsDir,
					ReadOnly:  mode.readOnly,
					TimeoutMs: 200,
					Code: `
						var hits = fs.grep("hello");
						var globAll = fs.glob("**/*");
						var globFifo = fs.glob("fifo.txt");
						({
							hitFiles: hits.map(function(h) { return h.file; }),
							globAll: globAll,
							globFifo: globFifo
						});
					`,
				})
				if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
					t.Fatalf("fs.grep/glob took too long: %v", elapsed)
				}
				if res.Error != "" {
					t.Fatalf("fs.grep/glob unexpected error: %s", res.Error)
				}
				raw, _ := json.Marshal(res.Result)
				var got struct {
					HitFiles []string `json:"hitFiles"`
					GlobAll  []string `json:"globAll"`
					GlobFifo []string `json:"globFifo"`
				}
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatalf("unmarshal grep/glob result: %v", err)
				}
				if len(got.GlobFifo) != 0 {
					t.Fatalf("expected fs.glob('fifo.txt') to be empty, got %v", got.GlobFifo)
				}
				for _, f := range got.GlobAll {
					if f == "fifo.txt" || f == "fifo_link.txt" {
						t.Fatalf("expected fs.glob('**/*') to skip FIFOs, got %v", got.GlobAll)
					}
				}
				foundHello := false
				for _, f := range got.HitFiles {
					if f == "hello.txt" {
						foundHello = true
					}
					if f == "fifo.txt" || f == "fifo_link.txt" {
						t.Fatalf("expected fs.grep to skip FIFOs, got %v", got.HitFiles)
					}
				}
				if !foundHello {
					t.Fatalf("expected fs.grep to match hello.txt, got %v", got.HitFiles)
				}
			})
		})
	}
}

func TestServeStdioFIFODoesNotBlockPing(t *testing.T) {
	wsDir, _, _ := setupFIFOWorkspace(t)

	codes := []string{
		`fs.read("fifo.txt")`,
		`fs.readLines("fifo.txt", 1, 2)`,
		`fs.stat("fifo.txt")`,
		`fs.grep("hello")`,
		`zip.list("fifo.txt")`,
		`zip.read("fifo.txt", "a.txt")`,
		`zip.grep("fifo.txt", "hello")`,
	}

	for _, code := range codes {
		t.Run(code, func(t *testing.T) {
			callReq := map[string]any{
				"jsonrpc": "2.0",
				"id":      2,
				"method":  "tools/call",
				"params": map[string]any{
					"name": "code_read",
					"arguments": map[string]any{
						"cwd":       wsDir,
						"code":      code,
						"timeoutMs": 200,
					},
				},
			}
			callBytes, err := json.Marshal(callReq)
			if err != nil {
				t.Fatal(err)
			}
			input := fmt.Sprintf("%s\n{\"jsonrpc\":\"2.0\",\"id\":3,\"method\":\"ping\"}\n", string(callBytes))

			var out bytes.Buffer
			done := make(chan error, 1)
			start := time.Now()
			go func() {
				done <- serveStdio(strings.NewReader(input), &out)
			}()

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("serveStdio error: %v", err)
				}
			case <-time.After(1 * time.Second):
				t.Fatalf("serveStdio deadlocked on %s", code)
			}

			if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
				t.Fatalf("serveStdio(%s) took too long: %v", code, elapsed)
			}

			lines := strings.Split(strings.TrimSpace(out.String()), "\n")
			if len(lines) != 2 {
				t.Fatalf("expected 2 JSON-RPC responses, got %d: %s", len(lines), out.String())
			}
			var foundPing bool
			for _, line := range lines {
				var resp rpcResponse
				if err := json.Unmarshal([]byte(line), &resp); err != nil {
					t.Fatalf("unmarshal response %q: %v", line, err)
				}
				if string(resp.ID) == "3" {
					if resp.Error != nil {
						t.Fatalf("expected successful ping id=3, got: %s", line)
					}
					foundPing = true
				}
			}
			if !foundPing {
				t.Fatalf("expected ping response id=3 in output: %s", out.String())
			}
		})
	}
}

func TestSandboxWriteRejectsFIFO(t *testing.T) {
	wsDir, _, _ := setupFIFOWorkspace(t)
	allowShell := false

	for _, atomic := range []bool{false, true} {
		for _, target := range []string{"fifo.txt", "fifo_link.txt"} {
			name := fmt.Sprintf("atomic=%v/%s", atomic, target)
			t.Run(name, func(t *testing.T) {
				atomicVal := atomic
				start := time.Now()
				res := runCodeExec(ExecRequest{
					ConfiguredRoot: wsDir,
					Cwd:            wsDir,
					ReadOnly:       false,
					AllowShell:     &allowShell,
					Atomic:         &atomicVal,
					TimeoutMs:      250,
					Code:           fmt.Sprintf(`fs.write(%q, "should not write")`, target),
				})
				elapsed := time.Since(start)
				if res.Error == "" {
					t.Fatalf("%s: expected error writing to FIFO, got result %#v", name, res.Result)
				}
				if !strings.Contains(res.Error, "not a regular file") {
					t.Fatalf("%s: expected 'not a regular file' error, got %q", name, res.Error)
				}
				if elapsed > 500*time.Millisecond {
					t.Fatalf("%s: expected prompt return (<500ms), took %v", name, elapsed)
				}
			})
		}
	}
}

func TestCommitStagedFIFOSwapDoesNotHang(t *testing.T) {
	base := t.TempDir()
	wsDir := filepath.Join(base, "ws")
	mustMkdirAll(t, wsDir)
	stagedFIFO := filepath.Join(base, "staged.fifo")
	if err := syscall.Mkfifo(stagedFIFO, 0o600); err != nil {
		t.Skipf("mkfifo not supported: %v", err)
	}

	targetPath := filepath.Join(wsDir, "target_fifo.txt")
	mustWriteFile(t, targetPath, "initial\n")
	pad0Path := filepath.Join(wsDir, "pad_000.txt")
	pad350Path := filepath.Join(wsDir, "pad_350.txt")

	stopSwap := make(chan struct{})
	swapDone := make(chan bool, 1)
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			select {
			case <-stopSwap:
				swapDone <- false
				return
			default:
			}
			if _, err := os.Stat(pad0Path); err == nil {
				if err := os.Rename(stagedFIFO, targetPath); err == nil {
					// Only guarantee commitStaged saw the FIFO before writing index 400
					// if pad_350.txt (well before index 400) has not materialized yet.
					_, err350 := os.Stat(pad350Path)
					swapDone <- os.IsNotExist(err350)
					return
				}
			}
			time.Sleep(100 * time.Microsecond)
		}
		swapDone <- false
	}()

	allowShell := false
	atomic := true
	code := `
		for (var i = 0; i < 400; i++) {
			var name = "pad_" + ("000" + i).slice(-3) + ".txt";
			fs.write(name, "padding-" + i + "\n");
		}
		fs.write("target_fifo.txt", "payload\n");
	`

	start := time.Now()
	res := runCodeExec(ExecRequest{
		ConfiguredRoot: wsDir,
		Cwd:            wsDir,
		ReadOnly:       false,
		AllowShell:     &allowShell,
		Atomic:         &atomic,
		TimeoutMs:      250,
		Code:           code,
	})
	elapsed := time.Since(start)
	close(stopSwap)
	swapped := <-swapDone

	if elapsed > 1500*time.Millisecond {
		t.Fatalf("commitStaged FIFO swap hung for %v (timeoutMs=250)", elapsed)
	}
	if swapped && res.Error == "" {
		t.Fatalf("expected error after target_fifo.txt was swapped to a FIFO, got nil error")
	}
}

