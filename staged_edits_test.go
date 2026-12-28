package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCodeExecDeclarativeEdits(t *testing.T) {
	dir := t.TempDir()
	aPath := filepath.Join(dir, "a.go")
	bPath := filepath.Join(dir, "b.txt")
	if err := os.WriteFile(aPath, []byte("package p\n\nfunc Foo() int {\n\treturn 1\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bPath, []byte("line1\nline2\nline3\nline4\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Read-only code_read must reject edits.
	var roReq ExecRequest
	if err := json.Unmarshal([]byte(`{"edits":[{"path":"a.go","target":"return 1","replacement":"return 2"}]}`), &roReq); err != nil {
		t.Fatalf("unmarshal edits: %v", err)
	}
	roReq.Cwd = dir
	roReq.ReadOnly = true
	if res := runCodeExec(roReq); !strings.Contains(res.Error, "disabled in read-only mode") {
		t.Fatalf("expected read-only rejection, got %q", res.Error)
	}

	// Strict JSON validation rejects unknown keys and null fields.
	var badReq ExecRequest
	if err := json.Unmarshal([]byte(`{"edits":[{"path":"a.go","target":"x","replacement":"y","bogus":true}]}`), &badReq); err == nil {
		t.Fatalf("expected error for unknown edit field")
	}

	// Sequential edits on the same file + line-range edit + dryRun preview.
	var dryReq ExecRequest
	if err := json.Unmarshal([]byte(`{"dryRun":true,"edits":[
		{"path":"a.go","target":"Foo","replacement":"Bar","wholeWord":true},
		{"path":"a.go","target":"return 1","replacement":"return 42"},
		{"path":"b.txt","startLine":2,"endLine":3,"replacement":"two\nthree","expectStart":"line2","expectEnd":"line3"}
	]}`), &dryReq); err != nil {
		t.Fatalf("unmarshal dryReq: %v", err)
	}
	dryReq.Cwd = dir
	dryRes := runCodeExec(dryReq)
	if dryRes.Error != "" || !dryRes.DryRun || len(dryRes.EditedFiles) != 2 {
		t.Fatalf("unexpected dryRun result: err=%q dry=%v edited=%v", dryRes.Error, dryRes.DryRun, dryRes.EditedFiles)
	}
	if raw, _ := os.ReadFile(aPath); !strings.Contains(string(raw), "Foo") {
		t.Fatalf("dryRun mutated a.go: %s", raw)
	}

	// Atomic rollback when a later edit fails.
	var rbReq ExecRequest
	if err := json.Unmarshal([]byte(`{"edits":[
		{"path":"a.go","target":"return 1","replacement":"return 99"},
		{"path":"b.txt","target":"DOES_NOT_EXIST","replacement":"x"}
	]}`), &rbReq); err != nil {
		t.Fatalf("unmarshal rbReq: %v", err)
	}
	rbReq.Cwd = dir
	rbRes := runCodeExec(rbReq)
	if rbRes.Error == "" || !rbRes.RolledBack {
		t.Fatalf("expected rollback on failed edit, got err=%q rolledBack=%v", rbRes.Error, rbRes.RolledBack)
	}
	if raw, _ := os.ReadFile(aPath); !strings.Contains(string(raw), "return 1") {
		t.Fatalf("rollback left a.go mutated: %s", raw)
	}

	// Real commit with edits-only (no code) + files together.
	var okReq ExecRequest
	if err := json.Unmarshal([]byte(`{"files":[{"path":"new.txt","content":"created\n"}],"edits":[
		{"path":"a.go","old":"Foo","new":"Baz","wholeWord":true},
		{"path":"a.go","target":"return 1","replacement":"return 7"},
		{"path":"b.txt","startLine":2,"endLine":3,"replacement":"two\nthree","expectStart":"line2","expectEnd":"line3"},
		{"path":"missing.txt","target":"x","replacement":"y","optional":true}
	]}`), &okReq); err != nil {
		t.Fatalf("unmarshal okReq: %v", err)
	}
	okReq.Cwd = dir
	okRes := runCodeExec(okReq)
	if okRes.Error != "" || len(okRes.EditedFiles) != 3 {
		t.Fatalf("unexpected commit result: err=%q edited=%v", okRes.Error, okRes.EditedFiles)
	}
	gotA, _ := os.ReadFile(aPath)
	if !strings.Contains(string(gotA), "func Baz()") || !strings.Contains(string(gotA), "return 7") {
		t.Fatalf("unexpected a.go after edits: %s", gotA)
	}
	gotB, _ := os.ReadFile(bPath)
	if string(gotB) != "line1\ntwo\nthree\nline4\n" {
		t.Fatalf("unexpected b.txt after line-range edit: %q", gotB)
	}
}

func TestFSAppend(t *testing.T) {
	dir := t.TempDir()
	aPath := filepath.Join(dir, "a.go")
	if err := os.WriteFile(aPath, []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Read-only mode must not expose fs.append.
	roRes := runCodeExec(ExecRequest{Cwd: dir, ReadOnly: true, Code: `typeof fs.append`})
	if roRes.Error != "" || roRes.Result != "undefined" {
		t.Fatalf("expected undefined fs.append in read-only mode, got err=%q res=%v", roRes.Error, roRes.Result)
	}

	// dryRun must preview without mutating disk.
	dryRes := runCodeExec(ExecRequest{
		Cwd:    dir,
		DryRun: true,
		Code:   `return fs.append("a.go", "\nfunc A() {}\n");`,
	})
	if dryRes.Error != "" || !dryRes.DryRun || len(dryRes.EditedFiles) != 1 {
		t.Fatalf("unexpected dryRun append result: err=%q dry=%v edited=%v", dryRes.Error, dryRes.DryRun, dryRes.EditedFiles)
	}
	if raw, _ := os.ReadFile(aPath); string(raw) != "package p\n" {
		t.Fatalf("dryRun mutated a.go: %q", raw)
	}

	// Atomic rollback restores existing file and removes newly created appended file on later error.
	rbRes := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
fs.append("a.go", "\nfunc Temp() {}\n");
fs.append("created.txt", "hello\n");
throw new Error("boom");
`,
	})
	if rbRes.Error == "" || !rbRes.RolledBack {
		t.Fatalf("expected rollback on throw, got err=%q rolledBack=%v", rbRes.Error, rbRes.RolledBack)
	}
	if raw, _ := os.ReadFile(aPath); string(raw) != "package p\n" {
		t.Fatalf("rollback left a.go mutated: %q", raw)
	}
	if _, err := os.Stat(filepath.Join(dir, "created.txt")); !os.IsNotExist(err) {
		t.Fatalf("rollback left created.txt behind: err=%v", err)
	}

	// Chained edit + append + new-file append + empty no-op commit cleanly.
	okRes := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
fs.edit("a.go", "package p", "package q");
var r1 = fs.append("a.go", "\nfunc B() {}\n");
var r2 = fs.append("a.go", "");
var r3 = fs.append("sub/new.txt", "first\n");
return { r1: r1, r2: r2, r3: r3 };
`,
	})
	if okRes.Error != "" {
		t.Fatalf("unexpected append error: %s", okRes.Error)
	}
	gotA, _ := os.ReadFile(aPath)
	if string(gotA) != "package q\n\nfunc B() {}\n" {
		t.Fatalf("unexpected a.go: %q", gotA)
	}
	gotNew, _ := os.ReadFile(filepath.Join(dir, "sub", "new.txt"))
	if string(gotNew) != "first\n" {
		t.Fatalf("unexpected sub/new.txt: %q", gotNew)
	}
}

func TestCodeExecDeclarativeLineRangeOptionalParity(t *testing.T) {
	dir := t.TempDir()
	aPath := filepath.Join(dir, "a.txt")
	bPath := filepath.Join(dir, "b.txt")
	if err := os.WriteFile(aPath, []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bPath, []byte("line1\nline2\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. optional:true skips invalid line range, expectStart mismatch, and expectEnd mismatch
	// without failing or rolling back prior edits.
	var optReq ExecRequest
	if err := json.Unmarshal([]byte(`{"edits":[
		{"path":"a.txt","target":"alpha","replacement":"ALPHA"},
		{"path":"b.txt","startLine":10,"endLine":12,"replacement":"x","optional":true},
		{"path":"b.txt","startLine":1,"endLine":2,"replacement":"x","expectStart":"NOPE","optional":true},
		{"path":"b.txt","startLine":1,"endLine":2,"replacement":"x","expectEnd":"NOPE","optional":true},
		{"path":"b.txt","startLine":1,"endLine":2,"replacement":"x","expectStart":"NOPE","soft":true,"optional":false}
	]}`), &optReq); err != nil {
		t.Fatalf("unmarshal optReq: %v", err)
	}
	optReq.Cwd = dir
	optRes := runCodeExec(optReq)
	if optRes.Error != "" || optRes.RolledBack {
		t.Fatalf("expected optional line-range mismatches to skip cleanly, got err=%q rolledBack=%v", optRes.Error, optRes.RolledBack)
	}
	if len(optRes.EditedFiles) != 1 || optRes.EditedFiles[0] != "a.txt" {
		t.Fatalf("expected only a.txt edited, got %v", optRes.EditedFiles)
	}
	if raw, _ := os.ReadFile(aPath); string(raw) != "ALPHA\nbeta\n" {
		t.Fatalf("prior edit to a.txt was not committed: %q", raw)
	}
	if raw, _ := os.ReadFile(bPath); string(raw) != "line1\nline2\nline3\n" {
		t.Fatalf("skipped optional edits mutated b.txt: %q", raw)
	}

	// 2. Explicit soft:false takes precedence over optional:true and rolls back prior edits.
	softFalseCases := []struct {
		name    string
		edit    string
		wantErr string
	}{
		{
			name:    "invalid_range",
			edit:    `{"path":"b.txt","startLine":10,"endLine":12,"replacement":"x","soft":false,"optional":true}`,
			wantErr: "invalid line range",
		},
		{
			name:    "expectStart_mismatch",
			edit:    `{"path":"b.txt","startLine":1,"endLine":2,"replacement":"x","expectStart":"NOPE","soft":false,"optional":true}`,
			wantErr: "expectStart",
		},
		{
			name:    "expectEnd_mismatch",
			edit:    `{"path":"b.txt","startLine":1,"endLine":2,"replacement":"x","expectEnd":"NOPE","soft":false,"optional":true}`,
			wantErr: "expectEnd",
		},
	}
	for _, tc := range softFalseCases {
		t.Run("soft_false_overrides_optional_"+tc.name, func(t *testing.T) {
			var req ExecRequest
			payload := `{"edits":[{"path":"a.txt","target":"ALPHA","replacement":"SHOULD_ROLLBACK"},` + tc.edit + `]}`
			if err := json.Unmarshal([]byte(payload), &req); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			req.Cwd = dir
			res := runCodeExec(req)
			if !strings.Contains(res.Error, tc.wantErr) || !res.RolledBack {
				t.Fatalf("expected %q error with rollback, got err=%q rolledBack=%v", tc.wantErr, res.Error, res.RolledBack)
			}
			if raw, _ := os.ReadFile(aPath); string(raw) != "ALPHA\nbeta\n" {
				t.Fatalf("rollback failed to preserve a.txt: %q", raw)
			}
		})
	}

	// 3. Hard errors must still fail and roll back even when optional:true is set.
	t.Run("hard_error_jail_escape_rolls_back", func(t *testing.T) {
		outsideDir := t.TempDir()
		outsideFile := filepath.Join(outsideDir, "outside.txt")
		if err := os.WriteFile(outsideFile, []byte("secret\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(dir, "escape_link.txt")
		if err := os.Symlink(outsideFile, linkPath); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		var req ExecRequest
		if err := json.Unmarshal([]byte(`{"edits":[
			{"path":"a.txt","target":"ALPHA","replacement":"SHOULD_ROLLBACK"},
			{"path":"escape_link.txt","startLine":1,"endLine":1,"replacement":"x","optional":true}
		]}`), &req); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		req.Cwd = dir
		res := runCodeExec(req)
		if res.Error == "" || !res.RolledBack {
			t.Fatalf("expected symlink jail escape failure with rollback, got err=%q rolledBack=%v", res.Error, res.RolledBack)
		}
		if raw, _ := os.ReadFile(aPath); string(raw) != "ALPHA\nbeta\n" {
			t.Fatalf("a.txt mutated on jail escape: %q", raw)
		}
	})

	t.Run("hard_error_read_only_rejected", func(t *testing.T) {
		var req ExecRequest
		if err := json.Unmarshal([]byte(`{"edits":[
			{"path":"b.txt","startLine":1,"endLine":1,"replacement":"x","optional":true}
		]}`), &req); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		req.Cwd = dir
		req.ReadOnly = true
		res := runCodeExec(req)
		if !strings.Contains(res.Error, "disabled in read-only mode") {
			t.Fatalf("expected read-only rejection even with optional:true, got %q", res.Error)
		}
	})

	t.Run("hard_error_git_config_write_denied_rolls_back", func(t *testing.T) {
		gitDir := filepath.Join(dir, ".git")
		if err := os.MkdirAll(gitDir, 0o755); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(gitDir, "config")
		if err := os.WriteFile(cfgPath, []byte("[core]\n\trepositoryformatversion = 0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var req ExecRequest
		if err := json.Unmarshal([]byte(`{"allowShell":false,"edits":[
			{"path":"a.txt","target":"ALPHA","replacement":"SHOULD_ROLLBACK"},
			{"path":".git/config","startLine":1,"endLine":1,"replacement":"[evil]","optional":true}
		]}`), &req); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		req.Cwd = dir
		res := runCodeExec(req)
		if res.Error == "" || !res.RolledBack {
			t.Fatalf("expected .git/config write denial with rollback, got err=%q rolledBack=%v", res.Error, res.RolledBack)
		}
		if raw, _ := os.ReadFile(aPath); string(raw) != "ALPHA\nbeta\n" {
			t.Fatalf("rollback failed after .git/config denial: %q", raw)
		}
	})

	t.Run("hard_error_write_quota_rolls_back", func(t *testing.T) {
		sb := &sandbox{
			root:            dir,
			atomic:          true,
			diffMode:        "stat",
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			committedData:   make(map[string][]byte),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
			ledger:          newExecLedger(),
		}
		// Leave only 20 bytes of write budget so edits[0] fits (16B) and edits[1] exceeds quota.
		if err := sb.ledger.recordWriteBytes(maxWriteBytesPerExec - 20); err != nil {
			t.Fatalf("seed write quota: %v", err)
		}
		var req ExecRequest
		if err := json.Unmarshal([]byte(`{"edits":[
			{"path":"a.txt","target":"ALPHA","replacement":"QUOTA_TEST"},
			{"path":"b.txt","startLine":1,"endLine":1,"replacement":"012345678901234567890123456789","optional":true}
		]}`), &req); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		res := stageRequestEdits(sb, req, execConfig{maxOut: defaultMaxOutByte}, time.Now())
		if res == nil || !strings.Contains(res.Error, "write byte quota exceeded") || !res.RolledBack {
			t.Fatalf("expected write byte quota error with rollback, got %+v", res)
		}
		if raw, _ := os.ReadFile(aPath); string(raw) != "ALPHA\nbeta\n" {
			t.Fatalf("a.txt unexpectedly mutated on write quota failure: %q", raw)
		}
	})
}

func TestCodeExecDeclarativeMultiLineRangeSameFileAdjustsLineShifts(t *testing.T) {
	ws := t.TempDir()
	orig := "L1\nL2\nL3\nL4\nL5\nL6\nL7\nL8\nL9\nL10\n"
	if err := os.WriteFile(filepath.Join(ws, "doc.txt"), []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	// Top-to-bottom edits with shrinking (2->1 lines), expanding (1->3 lines), and deletion (2->0 lines).
	var edits []StagedEdit
	raw := `[
		{"path":"doc.txt","startLine":2,"endLine":3,"expectStart":"L2","expectEnd":"L3","replacement":"L2_3"},
		{"path":"doc.txt","startLine":5,"endLine":5,"expectStart":"L5","replacement":"L5a\nL5b\nL5c"},
		{"path":"doc.txt","startLine":8,"endLine":9,"expectStart":"L8","expectEnd":"L9","replacement":""}
	]`
	if err := json.Unmarshal([]byte(raw), &edits); err != nil {
		t.Fatalf("unmarshal edits: %v", err)
	}
	res := runCodeExec(ExecRequest{Cwd: ws, Edits: edits})
	if res.Error != "" {
		t.Fatalf("multi-range edits failed: %s", res.Error)
	}
	gotBytes, err := os.ReadFile(filepath.Join(ws, "doc.txt"))
	if err != nil {
		t.Fatal(err)
	}
	want := "L1\nL2_3\nL4\nL5a\nL5b\nL5c\nL6\nL7\nL10\n"
	if string(gotBytes) != want {
		t.Fatalf("got:\n%q\nwant:\n%q", string(gotBytes), want)
	}

	// Overlapping line ranges on the same file must fail closed and roll back atomically.
	var badEdits []StagedEdit
	if err := json.Unmarshal([]byte(`[
		{"path":"doc.txt","startLine":1,"endLine":3,"replacement":"X"},
		{"path":"doc.txt","startLine":3,"endLine":4,"replacement":"Y"}
	]`), &badEdits); err != nil {
		t.Fatal(err)
	}
	badRes := runCodeExec(ExecRequest{Cwd: ws, Edits: badEdits})
	if !strings.Contains(badRes.Error, "overlaps earlier edits[0]") {
		t.Fatalf("expected overlap error, got: %q", badRes.Error)
	}
	afterBytes, _ := os.ReadFile(filepath.Join(ws, "doc.txt"))
	if string(afterBytes) != want {
		t.Fatalf("expected rollback to preserve file contents")
	}
}
