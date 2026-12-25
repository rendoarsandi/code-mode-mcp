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

func TestFSReplaceAllManyParallelDeterminismAndBufferIsolation(t *testing.T) {
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create 20 files with unique content so any scratch buffer aliasing
	// across workers corrupts either staged output or original snapshots.
	paths := make([]string, 0, 24)
	for i := range 20 {
		name := "file_" + string(rune('a'+i)) + ".go"
		rel := "pkg/" + name
		var content string
		if i%2 == 0 {
			content = "package pkg\n// unique-" + name + "\nfunc Fn" + string(rune('A'+i)) + "() { TargetSym(); TargetSymKeep() }\n"
		} else {
			content = "package pkg\n// untouched-" + name + "\nfunc Other" + string(rune('A'+i)) + "() {}\n"
		}
		mustWriteFile(t, filepath.Join(dir, filepath.FromSlash(rel)), content)
		paths = append(paths, rel)
	}
	// Include a duplicate canonical path and two missing files in the middle/end.
	paths = append(paths, "./pkg/file_a.go", "pkg/missing_1.go", "pkg/missing_2.go")

	// 1. Mix of in-memory staged file (file_b.go), disk matching files, disk non-matching
	//    files, canonical duplicate, and soft missing files preserves exact input order.
	res := runCodeExec(ExecRequest{
		Cwd:      dir,
		DiffMode: "full",
		Vars:     map[string]any{"paths": paths},
		Code: `
fs.write("pkg/file_b.go", "package pkg\n// staged-file_b.go\nfunc StagedB() { TargetSym() }\n");
return fs.replaceAll(vars.paths, "TargetSym", "RenamedSym", { wholeWord: true, optional: false, soft: true });
`,
	})
	if res.Error != "" {
		t.Fatalf("parallel replaceAll failed: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	// 20 unique existing files + 2 unique missing files = 22 scanned (./pkg/file_a.go deduped).
	if m["filesScanned"] != 22 {
		t.Fatalf("expected filesScanned=22, got %#v", m["filesScanned"])
	}
	if m["filesChanged"] != 11 {
		t.Fatalf("expected filesChanged=11 (10 even + 1 staged odd), got %#v", m["filesChanged"])
	}
	if m["totalOccurrences"] != 11 {
		t.Fatalf("expected totalOccurrences=11, got %#v", m["totalOccurrences"])
	}
	if m["ok"] != false {
		t.Fatalf("expected ok=false due to soft errors on untouched/missing files, got %#v", m["ok"])
	}

	changedFiles := m["files"].([]map[string]any)
	wantChanged := []string{
		"pkg/file_a.go", "pkg/file_b.go", "pkg/file_c.go", "pkg/file_e.go",
		"pkg/file_g.go", "pkg/file_i.go", "pkg/file_k.go", "pkg/file_m.go",
		"pkg/file_o.go", "pkg/file_q.go", "pkg/file_s.go",
	}
	if len(changedFiles) != len(wantChanged) {
		t.Fatalf("changedFiles len=%d, want %d: %#v", len(changedFiles), len(wantChanged), changedFiles)
	}
	for i, want := range wantChanged {
		if changedFiles[i]["file"] != want {
			t.Fatalf("changedFiles[%d]=%v, want %s", i, changedFiles[i]["file"], want)
		}
	}

	softErrs := m["errors"].([]map[string]any)
	// 9 untouched odd files (d,f,h,j,l,n,p,r,t) + 2 missing files = 11 soft errors in input order.
	wantErrFiles := []string{
		"pkg/file_d.go", "pkg/file_f.go", "pkg/file_h.go", "pkg/file_j.go",
		"pkg/file_l.go", "pkg/file_n.go", "pkg/file_p.go", "pkg/file_r.go",
		"pkg/file_t.go", "pkg/missing_1.go", "pkg/missing_2.go",
	}
	if len(softErrs) != len(wantErrFiles) {
		t.Fatalf("softErrs len=%d, want %d: %#v", len(softErrs), len(wantErrFiles), softErrs)
	}
	for i, want := range wantErrFiles {
		if softErrs[i]["file"] != want {
			t.Fatalf("softErrs[%d]=%v, want %s", i, softErrs[i]["file"], want)
		}
	}

	// Verify every modified file on disk has its own intact unique marker and replacement,
	// and diff output preserves each file's unique original line (proving no scratch aliasing).
	for i := 0; i < 20; i += 2 {
		name := "file_" + string(rune('a'+i)) + ".go"
		gotBytes, err := os.ReadFile(filepath.Join(pkgDir, name))
		if err != nil {
			t.Fatal(err)
		}
		got := string(gotBytes)
		if !strings.Contains(got, "// unique-"+name) || !strings.Contains(got, "RenamedSym()") || !strings.Contains(got, "TargetSymKeep()") {
			t.Fatalf("file %s corrupted or missing replacement:\n%s", name, got)
		}
	}
	allDiffs := strings.Join(res.Diffs, "\n")
	if !strings.Contains(allDiffs, "-func FnA() { TargetSym(); TargetSymKeep() }") || !strings.Contains(allDiffs, "+func FnA() { RenamedSym(); TargetSymKeep() }") {
		t.Fatalf("expected intact diff for file_a.go, got:\n%s", allDiffs)
	}
	if !strings.Contains(allDiffs, "-func FnS() { TargetSym(); TargetSymKeep() }") || !strings.Contains(allDiffs, "+func FnS() { RenamedSym(); TargetSymKeep() }") {
		t.Fatalf("expected intact diff for file_s.go, got:\n%s", allDiffs)
	}

	// 2. First fatal error in input order is deterministic across repeated parallel runs.
	fatalPaths := []string{
		"pkg/file_a.go", "pkg/file_c.go", "pkg/first_missing.go",
		"pkg/file_e.go", "pkg/file_g.go", "pkg/file_i.go",
		"pkg/file_k.go", "pkg/second_missing.go", "pkg/file_m.go",
	}
	for range 5 {
		fRes := runCodeExec(ExecRequest{
			Cwd:  dir,
			Vars: map[string]any{"paths": fatalPaths},
			Code: `fs.replaceAll(vars.paths, "RenamedSym", "FinalSym", { optional: false });`,
		})
		if !strings.Contains(fRes.Error, "pkg/first_missing.go") {
			t.Fatalf("expected first fatal error for pkg/first_missing.go, got: %q", fRes.Error)
		}
		if len(fRes.EditedFiles) != 0 {
			t.Fatalf("expected zero edited files on fatal error, got %v", fRes.EditedFiles)
		}
	}
}

func TestFSReplaceAllManyPreFlightPolicyGateBlocksBeforeDiskRead(t *testing.T) {
	dir := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	mustWriteFile(t, outsideFile, "secret\n")

	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(dir, ".git", "config"), "[core]\n\trepositoryformatversion = 0\n")

	// Place an oversized (>maxReadBytesPerExec) sparse file at index 0 alongside 9 normal
	// files (len(paths) > 4 triggers parallel mode). If any worker attempted to read before
	// the pre-flight policy gate, it would hit read quota exceeded instead of the policy error.
	createSparseFile(t, filepath.Join(dir, "f0.go"), 80<<20)
	basePaths := make([]string, 0, 11)
	basePaths = append(basePaths, "f0.go")
	for i := 1; i < 10; i++ {
		rel := "f" + string(rune('0'+i)) + ".go"
		mustWriteFile(t, filepath.Join(dir, rel), "package demo\n// Target\n"+strings.Repeat("x", 4096)+"\n")
		basePaths = append(basePaths, rel)
	}

	allowShell := false

	// 1. Blocked Git metadata path at the end of the batch must be rejected by the
	//    pre-flight gate BEFORE any worker reads f0.go..f9.go.
	gitPaths := append(append([]string(nil), basePaths...), ".git/config")
	resGit := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Vars:       map[string]any{"paths": gitPaths},
		Code: `
let errMsg = "";
try {
	fs.replaceAll(vars.paths, "Target", "Replaced");
} catch (e) {
	errMsg = String(e);
}
return { errMsg };
`,
	})
	if resGit.Error != "" {
		t.Fatalf("unexpected outer error: %s", resGit.Error)
	}
	gitMap := resGit.Result.(map[string]any)
	if !strings.Contains(gitMap["errMsg"].(string), "allowShell=false") {
		t.Fatalf("expected allowShell=false rejection for .git/config, got %q", gitMap["errMsg"])
	}
	if len(resGit.EditedFiles) != 0 {
		t.Fatalf("expected zero edited files when .git/config is blocked, got %v", resGit.EditedFiles)
	}

	// 2. Escaping symlink at the end of the batch must also be rejected before any disk read.
	escapeLink := filepath.Join(dir, "escape.go")
	if err := os.Symlink(outsideFile, escapeLink); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	escapePaths := append(append([]string(nil), basePaths...), "escape.go")
	resEscape := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Vars:       map[string]any{"paths": escapePaths},
		Code:       `fs.replaceAll(vars.paths, "Target", "Replaced");`,
	})
	if !strings.Contains(resEscape.Error, "escapes workspace root") {
		t.Fatalf("expected workspace escape error before disk read, got %q", resEscape.Error)
	}
	if len(resEscape.EditedFiles) != 0 {
		t.Fatalf("expected zero edited files on escaping symlink, got %v", resEscape.EditedFiles)
	}
}

func setupFSReplaceAllManyBenchRepo(b *testing.B, fileCount, matchCount int) (string, []string) {
	b.Helper()
	dir := b.TempDir()
	pkgDir := filepath.Join(dir, "pkg")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		b.Fatal(err)
	}
	filler := strings.Repeat("// filler comment line for realistic ~20KB Go source file size\n", 300)
	paths := make([]string, 0, fileCount)
	for i := range fileCount {
		subDir := filepath.Join(pkgDir, "mod"+string(rune('a'+(i/50))))
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			b.Fatal(err)
		}
		name := "f" + string(rune('a'+(i/26)%26)) + string(rune('a'+i%26)) + "_" + string(rune('0'+i%10)) + ".go"
		rel := filepath.ToSlash(filepath.Join("pkg", "mod"+string(rune('a'+(i/50))), name))
		body := "package mod\n\n" + filler + "\nfunc helper() {}\n"
		if i < matchCount {
			body = "package mod\n\n" + filler + "\nfunc use() { LegacyTargetSymbol(); LegacyTargetSymbolExtra() }\n"
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte(body), 0o644); err != nil {
			b.Fatal(err)
		}
		paths = append(paths, rel)
	}
	return dir, paths
}

func BenchmarkCat1_FSReplaceAllMany_PreResolvedPaths(b *testing.B) {
	dir, paths := setupFSReplaceAllManyBenchRepo(b, 400, 10)
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		var code string
		if i%2 == 0 {
			code = `return fs.replaceAll(vars.paths, "LegacyTargetSymbol", "ModernTargetSymbol", { wholeWord: true });`
		} else {
			code = `return fs.replaceAll(vars.paths, "ModernTargetSymbol", "LegacyTargetSymbol", { wholeWord: true });`
		}
		res := runCodeExec(ExecRequest{
			Cwd:      dir,
			DiffMode: "none",
			Vars:     map[string]any{"paths": paths},
			Code:     code,
		})
		if res.Error != "" {
			b.Fatalf("replaceAll failed: %s", res.Error)
		}
	}
}

func BenchmarkCat1_FSReplaceAllMany_DryRun(b *testing.B) {
	dir, paths := setupFSReplaceAllManyBenchRepo(b, 400, 10)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res := runCodeExec(ExecRequest{
			Cwd:      dir,
			DryRun:   true,
			DiffMode: "none",
			Vars:     map[string]any{"paths": paths},
			Code:     `return fs.replaceAll(vars.paths, "LegacyTargetSymbol", "ModernTargetSymbol", { wholeWord: true });`,
		})
		if res.Error != "" {
			b.Fatalf("replaceAll dryRun failed: %s", res.Error)
		}
	}
}
