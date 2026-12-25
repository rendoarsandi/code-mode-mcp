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

func TestFSReplaceAllManyAndGrepManyDefault200(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 60; i++ {
		p := filepath.Join(dir, "pkg", "f"+string(rune('a'+(i-1)/26))+string(rune('a'+(i-1)%26))+".go")
		content := "package pkg\n// OldSym comment\nfunc use() { OldSym(); OldSymExtra() }\n"
		if i > 55 {
			content = "package pkg\nfunc untouched() {}\n"
		}
		mustWriteFile(t, p, content)
	}

	// 1. fs.grepMany default maxHitsPerPattern (200) returns all 110 hits without truncating at 50.
	gmRes := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: `
const gm = fs.grepMany(["OldSym", "NewSym"], "**/*.go");
return { count: gm[0].count, truncated: !!gm[0].truncated, newCount: gm[1].count };
`,
	})
	if gmRes.Error != "" {
		t.Fatalf("grepMany failed: %s", gmRes.Error)
	}
	gmMap := gmRes.Result.(map[string]any)
	if gmMap["count"] != int64(110) || gmMap["truncated"] != false {
		t.Fatalf("expected 110 untruncated grepMany hits, got %#v", gmMap)
	}

	// 2. fs.replaceAll(pathsArray, old, new, { wholeWord: true }) renames all 55 matching files in one call,
	// skips the 5 untouched files, preserves OldSymExtra, and reports compact footer edited=55 files.
	repRes := runCodeExec(ExecRequest{
		Cwd:      dir,
		DiffMode: "stat",
		Code: `
const files = fs.glob("**/*.go");
return fs.replaceAll(files, "OldSym", "NewSym", { wholeWord: true });
`,
	})
	if repRes.Error != "" {
		t.Fatalf("multi-file fs.replaceAll failed: %s", repRes.Error)
	}
	m := repRes.Result.(map[string]any)
	if m["ok"] != true || m["filesScanned"] != 60 || m["filesChanged"] != 55 || m["totalOccurrences"] != 110 {
		t.Fatalf("unexpected multi-file replaceAll result: %#v", m)
	}
	if len(repRes.EditedFiles) != 55 {
		t.Fatalf("expected 55 edited files, got %d", len(repRes.EditedFiles))
	}
	formatted := formatExecResult(repRes)
	if !strings.Contains(formatted, "edited=55 files]") {
		t.Fatalf("expected diff-aware footer edited=55 files], got tail: %q", formatted[max(0, len(formatted)-120):])
	}
	got, err := os.ReadFile(filepath.Join(dir, "pkg", "faa.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "NewSym()") || !strings.Contains(string(got), "OldSymExtra()") {
		t.Fatalf("expected wholeWord preservation, got:\n%s", string(got))
	}

	// 3. Explicit { optional: false } aborts before staging any writes when a later file has no match.
	strictRes := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `fs.replaceAll(["pkg/faa.go", "pkg/fcd.go"], "NewSym", "FinalSym", { optional: false });`,
	})
	if strictRes.Error == "" || len(strictRes.EditedFiles) != 0 {
		t.Fatalf("expected strict multi-file replaceAll error with zero staged edits, got err=%q edited=%v", strictRes.Error, strictRes.EditedFiles)
	}
	gotAfter, _ := os.ReadFile(filepath.Join(dir, "pkg", "faa.go"))
	if strings.Contains(string(gotAfter), "FinalSym") {
		t.Fatalf("expected prepare-phase abort to keep NewSym in faa.go, got:\n%s", string(gotAfter))
	}
}

func TestFSReplaceAllManyAtomicPrepareAndMissingFiles(t *testing.T) {
	dir := t.TempDir()
	aPath := filepath.Join(dir, "a.go")
	bPath := filepath.Join(dir, "b.go")
	mustWriteFile(t, aPath, "package demo\nfunc Old() {}\n")
	mustWriteFile(t, bPath, "package demo\nfunc Other() {}\n")

	// 1. Caught mid-batch failure leaves zero staged writes (a.go must NOT be modified on disk or in sandbox).
	caughtRes := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
let caught = "";
try {
	fs.replaceAll(["a.go", "b.go"], "Old", "New", { optional: false });
} catch (e) {
	caught = String(e);
}
return { caught, afterA: fs.read("a.go") };
`,
	})
	if caughtRes.Error != "" {
		t.Fatalf("unexpected error: %s", caughtRes.Error)
	}
	if len(caughtRes.EditedFiles) != 0 {
		t.Fatalf("expected zero edited files after caught mid-batch failure, got %v", caughtRes.EditedFiles)
	}
	cm := caughtRes.Result.(map[string]any)
	if !strings.Contains(cm["caught"].(string), "not found") {
		t.Fatalf("expected caught not-found error, got %q", cm["caught"])
	}
	if !strings.Contains(cm["afterA"].(string), "func Old()") {
		t.Fatalf("expected a.go to remain unstaged after caught error, got %q", cm["afterA"])
	}
	if diskA, _ := os.ReadFile(aPath); !strings.Contains(string(diskA), "func Old()") {
		t.Fatalf("expected a.go on disk to remain untouched, got %q", string(diskA))
	}

	// 2. Missing file with { optional: false } throws workspace-relative error (no host path leak)
	//    and stages nothing even when caught in JS.
	missStrict := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
let caught = "";
try {
	fs.replaceAll(["a.go", "sub/missing.go"], "Old", "New", { optional: false });
} catch (e) {
	caught = String(e);
}
return { caught, afterA: fs.read("a.go") };
`,
	})
	if missStrict.Error != "" {
		t.Fatalf("unexpected error: %s", missStrict.Error)
	}
	if len(missStrict.EditedFiles) != 0 {
		t.Fatalf("expected zero edited files after caught missing-file error, got %v", missStrict.EditedFiles)
	}
	msm := missStrict.Result.(map[string]any)
	caughtMsg := msm["caught"].(string)
	if !strings.Contains(caughtMsg, "sub/missing.go") || strings.Contains(caughtMsg, dir) {
		t.Fatalf("expected workspace-relative missing-file error without host path %q, got %q", dir, caughtMsg)
	}
	if !strings.Contains(msm["afterA"].(string), "func Old()") {
		t.Fatalf("expected a.go to remain unstaged after caught missing-file error, got %q", msm["afterA"])
	}

	// 3. Missing file with { optional: false, soft: true } records soft error without host path leak
	//    and still applies valid edits.
	missSoft := runCodeExec(ExecRequest{
		Cwd:    dir,
		DryRun: true,
		Code:   `return fs.replaceAll(["a.go", "sub/missing.go"], "Old", "New", { optional: false, soft: true });`,
	})
	if missSoft.Error != "" {
		t.Fatalf("unexpected error in soft missing-file mode: %s", missSoft.Error)
	}
	softMap := missSoft.Result.(map[string]any)
	if softMap["ok"] != false || softMap["filesChanged"] != 1 {
		t.Fatalf("unexpected soft missing-file result: %#v", softMap)
	}
	softErrs, ok := softMap["errors"].([]map[string]any)
	if !ok || len(softErrs) != 1 {
		t.Fatalf("expected 1 soft error, got %#v", softMap["errors"])
	}
	softErrMsg, _ := softErrs[0]["error"].(string)
	if softErrs[0]["file"] != "sub/missing.go" || !strings.Contains(softErrMsg, "sub/missing.go") || strings.Contains(softErrMsg, dir) {
		t.Fatalf("expected relative-path soft error without host path %q, got %#v", dir, softErrs[0])
	}

	// 4. Default multi-file mode (optional: true) skips missing files cleanly.
	missOpt := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `return fs.replaceAll(["a.go", "sub/missing.go"], "Old", "New");`,
	})
	if missOpt.Error != "" {
		t.Fatalf("expected default optional:true to skip missing file, got error: %s", missOpt.Error)
	}
	optMap := missOpt.Result.(map[string]any)
	if optMap["ok"] != true || optMap["filesChanged"] != 1 || optMap["totalOccurrences"] != 1 {
		t.Fatalf("unexpected optional missing-file result: %#v", optMap)
	}
	if diskA, _ := os.ReadFile(aPath); !strings.Contains(string(diskA), "func New()") {
		t.Fatalf("expected a.go to be updated to New, got %q", string(diskA))
	}
}

func TestFSReplaceAllNullOptsAndTrailingUndefinedObjectSpec(t *testing.T) {
	dir := t.TempDir()
	aPath := filepath.Join(dir, "a.go")
	bPath := filepath.Join(dir, "b.go")
	mustWriteFile(t, aPath, "package demo\nfunc Alpha() { Alpha() }\n")
	mustWriteFile(t, bPath, "package demo\nfunc Beta() {}\n")

	// 1. { optional: null } preserves fs.replaceAll multi-file default optional: true.
	nullOptRes := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: `return fs.replaceAll(["a.go", "b.go", "missing.go"], "Alpha", "Gamma", { optional: null });`,
	})
	if nullOptRes.Error != "" {
		t.Fatalf("expected { optional: null } to preserve default optional:true, got error: %s", nullOptRes.Error)
	}
	nm := nullOptRes.Result.(map[string]any)
	if nm["ok"] != true || nm["filesChanged"] != 1 || nm["totalOccurrences"] != 2 {
		t.Fatalf("unexpected result with { optional: null }: %#v", nm)
	}

	// 2. Plain object edit spec with a trailing undefined 4th argument does not coerce to "[object Object]".
	undefArgRes := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `({
			singleEdit: fs.edit("b.go", { target: "Beta", replacement: "Delta" }, undefined, undefined),
			singleReplaceAll: fs.replaceAll("a.go", { old: "Gamma", new: "Epsilon" }, { wholeWord: true }, undefined),
			batchReplaceAll: fs.replaceAll(["a.go", "b.go"], { find: "Epsilon", replace: "Zeta" }, undefined, undefined),
		})`,
	})
	if undefArgRes.Error != "" {
		t.Fatalf("object spec with trailing undefined 4th arg failed: %s", undefArgRes.Error)
	}
	gotA, _ := os.ReadFile(aPath)
	gotB, _ := os.ReadFile(bPath)
	if !strings.Contains(string(gotA), "func Zeta() { Zeta() }") {
		t.Fatalf("expected a.go to contain Zeta, got %q", string(gotA))
	}
	if !strings.Contains(string(gotB), "func Delta()") {
		t.Fatalf("expected b.go to contain Delta, got %q", string(gotB))
	}

	// 3. fs.grepMany item { ignoreCase: null } inherits top-level ignoreCase: true.
	grepRes := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `fs.grepMany([{ pattern: "zeta", ignoreCase: null }], "*.go", { ignoreCase: true })[0].count`,
	})
	if grepRes.Error != "" || grepRes.Result != int64(1) {
		t.Fatalf("expected ignoreCase:null to inherit top-level ignoreCase:true, got err=%q res=%#v", grepRes.Error, grepRes.Result)
	}
}
