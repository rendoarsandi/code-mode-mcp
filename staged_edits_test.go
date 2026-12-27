package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

