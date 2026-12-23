package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFSReplaceAll(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sample.go")
	mustWriteFile(t, p, "package demo\nfunc Foo() { Foo(); FooBar() }\n")

	// code_read must not expose fs.replaceAll.
	roRes := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `typeof fs.replaceAll`,
	})
	if roRes.Error != "" || roRes.Result != "undefined" {
		t.Fatalf("code_read should not expose fs.replaceAll, got err=%q res=%#v", roRes.Error, roRes.Result)
	}

	// dryRun previews replacement without mutating disk.
	dryRes := runCodeExec(ExecRequest{
		Cwd:      dir,
		DryRun:   true,
		DiffMode: "stat",
		Code:     `return fs.replaceAll("sample.go", "Foo", "Baz", { wholeWord: true });`,
	})
	if dryRes.Error != "" {
		t.Fatalf("dryRun replaceAll failed: %s", dryRes.Error)
	}
	m := dryRes.Result.(map[string]any)
	if m["changed"] != true || m["occurrences"] != int64(2) {
		t.Fatalf("unexpected dryRun result: %#v", m)
	}

	// Default wholeWord=false replaces all 3 occurrences including FooBar -> BazBar; explicit replaceAll:false restores single-match guard.
	guardRes := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `fs.replaceAll("sample.go", "Foo", "Baz", { replaceAll: false });`,
	})
	if !strings.Contains(guardRes.Error, "matched 3 times") || !strings.Contains(guardRes.Error, "fs.replaceAll") {
		t.Fatalf("expected replaceAll:false guard error, got: %q", guardRes.Error)
	}

	// Actual replace with wholeWord:true renames Foo twice and preserves FooBar.
	okRes := runCodeExec(ExecRequest{
		Cwd:      dir,
		DiffMode: "stat",
		Code:     `return fs.replaceAll("sample.go", { old: "Foo", new: "Baz" }, { wholeWord: true });`,
	})
	if okRes.Error != "" {
		t.Fatalf("replaceAll failed: %s", okRes.Error)
	}
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	want := "package demo\nfunc Baz() { Baz(); FooBar() }\n"
	if string(got) != want {
		t.Fatalf("file mismatch:\ngot:  %q\nwant: %q", string(got), want)
	}

	// Multi-edit array inherits replaceAll:true default.
	multiRes := runCodeExec(ExecRequest{
		Cwd:      dir,
		DiffMode: "stat",
		Code:     `return fs.replaceAll("sample.go", [{ target: "Baz", replacement: "Qux" }], { wholeWord: true });`,
	})
	if multiRes.Error != "" {
		t.Fatalf("multi replaceAll failed: %s", multiRes.Error)
	}
	got2, _ := os.ReadFile(p)
	want2 := "package demo\nfunc Qux() { Qux(); FooBar() }\n"
	if string(got2) != want2 {
		t.Fatalf("multi file mismatch:\ngot:  %q\nwant: %q", string(got2), want2)
	}
}
