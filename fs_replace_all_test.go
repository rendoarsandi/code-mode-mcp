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

func TestFSEditAllAliasAndGrepCaseFlags(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "demo.go")
	mustWriteFile(t, p, "package demo\nfunc Alpha() { Alpha(); alpha() }\n")

	// { all: true } acts as an alias for { replaceAll: true }.
	res := runCodeExec(ExecRequest{
		Cwd:      dir,
		DiffMode: "stat",
		Code:     `return fs.edit("demo.go", "Alpha", "Beta", { all: true });`,
	})
	if res.Error != "" {
		t.Fatalf("fs.edit with { all: true } failed: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	if m["changed"] != true || m["occurrences"] != int64(2) {
		t.Fatalf("unexpected { all: true } result: %#v", m)
	}
	// Explicit replaceAll: false takes precedence over all: true.
	prec := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `fs.edit("demo.go", "Beta", "Gamma", { all: true, replaceAll: false });`,
	})
	if !strings.Contains(prec.Error, "matched 2 times") {
		t.Fatalf("expected replaceAll:false precedence error, got: %q", prec.Error)
	}

	// fs.grep and fs.grepMany honor ignoreCase and flags: "i".
	searchRes := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: `({
			g1: fs.grep("beta", "*.go", { ignoreCase: true }).length,
			g2: fs.grep("beta", "*.go", { flags: "i" }).length,
			gm1: fs.grepMany(["beta"], "*.go", { flags: "i" })[0].count,
			gm2: fs.grepMany([{ pattern: "beta", ignoreCase: true }], "*.go")[0].count,
			gm3: fs.grepMany([{ pattern: "beta", ignoreCase: false }], "*.go", { ignoreCase: true })[0].count,
		})`,
	})
	if searchRes.Error != "" {
		t.Fatalf("case-insensitive grep failed: %s", searchRes.Error)
	}
	sm := searchRes.Result.(map[string]any)
	if sm["g1"] != int64(1) || sm["g2"] != int64(1) || sm["gm1"] != int64(1) || sm["gm2"] != int64(1) || sm["gm3"] != int64(0) {
		t.Fatalf("unexpected grep results: %#v", sm)
	}
}
