package main

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestStrictGojaShellParallelAndCheckAllArgs(t *testing.T) {
	dir := t.TempDir()

	invalidFirstArgs := []struct {
		name string
		expr string
	}{
		{"null", `null`},
		{"undefined", `undefined`},
		{"number", `42`},
		{"string", `"echo hi"`},
		{"plain_object", `{ commands: ["echo hi"] }`},
		{"regexp", `/echo/`},
		{"function", `function() {}`},
		{"non_string_element", `[123]`},
		{"null_element", `[null]`},
	}

	for _, fn := range []string{"sh.parallel", "sh.checkAll"} {
		for _, tc := range invalidFirstArgs {
			t.Run(fn+"_"+tc.name, func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:  dir,
					Code: fn + `(` + tc.expr + `);`,
				})
				if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, fn) {
					t.Fatalf("%s(%s) expected TypeError naming %s, got: %q", fn, tc.expr, fn, res.Error)
				}
			})
		}
	}

	invalidParallelOpts := []struct {
		name string
		expr string
	}{
		{"string", `"bad"`},
		{"array", `["bad"]`},
		{"regexp", `/bad/`},
		{"function", `function() {}`},
		{"number", `123`},
	}
	for _, tc := range invalidParallelOpts {
		t.Run("sh.parallel_opts_"+tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:  dir,
				Code: `sh.parallel(["echo ok"], ` + tc.expr + `);`,
			})
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, "sh.parallel") {
				t.Fatalf("sh.parallel opts=%s expected TypeError, got: %q", tc.expr, res.Error)
			}
		})
	}

	// Empty arrays must still return empty results cleanly.
	resEmpty := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			var p = sh.parallel([]);
			var c = sh.checkAll([]);
			({ pLen: p.length, cOk: c.ok, cTotal: c.total, cLen: c.results.length });
		`,
	})
	if resEmpty.Error != "" {
		t.Fatalf("empty array sh.parallel/sh.checkAll failed: %s", resEmpty.Error)
	}
	m := resEmpty.Result.(map[string]any)
	if m["pLen"] != int64(0) || m["cOk"] != true || m["cTotal"] != int64(0) || m["cLen"] != int64(0) {
		t.Fatalf("unexpected empty parallel/checkAll result: %#v", m)
	}
}

func TestStrictGojaGitArgsAndShowRevOpts(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	mustWriteFile(t, filepath.Join(repo, "a.go"), "package a\n// first commit\n")
	runGit("add", "a.go")
	runGit("commit", "-m", "FIRST_COMMIT_MSG")
	mustWriteFile(t, filepath.Join(repo, "a.go"), "package a\n// second commit\n")
	runGit("add", "a.go")
	runGit("commit", "-m", "SECOND_COMMIT_MSG")

	allowFalse := false

	// git.show honors rev and ref inside options objects.
	resShow := runCodeExec(ExecRequest{
		Cwd:        repo,
		ReadOnly:   true,
		AllowShell: &allowFalse,
		Code: `({
			byRev: git.show({ rev: "HEAD~1", stat: true }),
			byRef: git.show({ ref: "HEAD~1" }),
			byHead: git.show({ stat: true }),
		})`,
	})
	if resShow.Error != "" {
		t.Fatalf("git.show with rev/ref options failed: %s", resShow.Error)
	}
	mShow := resShow.Result.(map[string]any)
	if !strings.Contains(mShow["byRev"].(string), "FIRST_COMMIT_MSG") || strings.Contains(mShow["byRev"].(string), "SECOND_COMMIT_MSG") {
		t.Fatalf("expected git.show({ rev: 'HEAD~1', stat: true }) to inspect FIRST_COMMIT_MSG, got: %q", mShow["byRev"])
	}
	if !strings.Contains(mShow["byRef"].(string), "FIRST_COMMIT_MSG") || strings.Contains(mShow["byRef"].(string), "SECOND_COMMIT_MSG") {
		t.Fatalf("expected git.show({ ref: 'HEAD~1' }) to inspect FIRST_COMMIT_MSG, got: %q", mShow["byRef"])
	}
	if !strings.Contains(mShow["byHead"].(string), "SECOND_COMMIT_MSG") {
		t.Fatalf("expected git.show({ stat: true }) to default to HEAD, got: %q", mShow["byHead"])
	}

	// git.show still enforces validateGitRef on rev/ref in options.
	for _, code := range []string{
		`git.show({ rev: "--output=pwn.txt" })`,
		`git.show({ ref: "-p" })`,
		`git.show({ rev: "HEAD\n--stat" })`,
	} {
		res := runCodeExec(ExecRequest{Cwd: repo, ReadOnly: true, AllowShell: &allowFalse, Code: code})
		if res.Error == "" {
			t.Fatalf("expected %s to fail validateGitRef, got success", code)
		}
	}

	// Strict TypeError rejections for git.diff, git.log, git.show.
	rejectCases := []struct {
		name     string
		code     string
		wantText string
	}{
		{"git.diff string", `git.diff("src/main.go")`, "git.diff"},
		{"git.diff array", `git.diff(["a.go"])`, "git.diff"},
		{"git.diff number", `git.diff(1)`, "git.diff"},
		{"git.diff regexp", `git.diff(/a/)`, "git.diff"},
		{"git.diff function", `git.diff(function(){})`, "git.diff"},
		{"git.log array", `git.log(["a.go"])`, "git.log"},
		{"git.log regexp", `git.log(/a/)`, "git.log"},
		{"git.log function", `git.log(function(){})`, "git.log"},
		{"git.log string", `git.log("HEAD")`, "git.log"},
		{"git.log zero", `git.log(0)`, "git.log"},
		{"git.show array", `git.show(["HEAD"])`, "git.show"},
		{"git.show regexp", `git.show(/HEAD/)`, "git.show"},
		{"git.show number", `git.show(123)`, "git.show"},
		{"git.show boolean", `git.show(true)`, "git.show"},
		{"git.show bad opts array", `git.show("HEAD", ["a.go"])`, "git.show"},
		{"git.show bad opts regexp", `git.show("HEAD", /a/)`, "git.show"},
		{"git.show bad rev type", `git.show({ rev: 123 })`, "git.show"},
		{"git.show bad ref type", `git.show({ ref: ["HEAD"] })`, "git.show"},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:        repo,
				ReadOnly:   true,
				AllowShell: &allowFalse,
				Code:       tc.code,
			})
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.wantText) {
				t.Fatalf("%s expected TypeError containing %q, got: %q", tc.code, tc.wantText, res.Error)
			}
		})
	}

	// Valid git.diff(true) and git.diff(false) still work.
	resBoolDiff := runCodeExec(ExecRequest{
		Cwd:        repo,
		ReadOnly:   true,
		AllowShell: &allowFalse,
		Code:       `({ t: git.diff(true), f: git.diff(false) })`,
	})
	if resBoolDiff.Error != "" {
		t.Fatalf("git.diff(boolean) failed: %s", resBoolDiff.Error)
	}
}

func TestStrictGojaSearchGlobAndBatchArgs(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "a.go"), "package a\n// foo\n")
	mustWriteFile(t, filepath.Join(dir, "b.ts"), "export const foo = 1;\n")
	allowFalse := false

	rejectCases := []struct {
		name     string
		code     string
		wantText string
	}{
		{"fs.grep array glob", `fs.grep("foo", ["*.go", "*.ts"])`, "{*.go,*.ts}"},
		{"fs.grep opts array glob", `fs.grep("foo", { glob: ["*.go"] })`, "{*.go,*.ts}"},
		{"fs.grep opts array pattern", `fs.grep("foo", { pattern: ["*.go"] })`, "{*.go,*.ts}"},
		{"fs.grep opts regexp glob", `fs.grep("foo", { glob: /\.go$/ })`, "must be a string"},
		{"fs.grep opts number glob", `fs.grep("foo", { glob: 123 })`, "must be a string"},
		{"fs.grep arg2 array", `fs.grep("foo", "*.go", ["bad"])`, "third argument"},
		{"fs.grep arg2 regexp", `fs.grep("foo", "*.go", /bad/)`, "third argument"},
		{"fs.grep arg2 string", `fs.grep("foo", "*.go", "bad")`, "third argument"},
		{"fs.glob object arg0", `fs.glob({ pattern: "*.go" })`, "fs.glob"},
		{"fs.glob array arg0", `fs.glob(["*.go"])`, "{*.go,*.ts}"},
		{"fs.glob number arg0", `fs.glob(123)`, "fs.glob"},
		{"fs.glob array arg1", `fs.glob("*.go", ["bad"])`, "fs.glob"},
		{"fs.glob regexp arg1", `fs.glob("*.go", /bad/)`, "fs.glob"},
		{"fs.glob string arg1", `fs.glob("*.go", "bad")`, "fs.glob"},
		{"fs.glob zero arg1", `fs.glob("*.go", 0)`, "fs.glob"},
		{"fs.glob overflow float arg1", `fs.glob("*.go", 1e25)`, "fs.glob"},
		{"fs.grep boxed String arg1", `fs.grep("foo", new String("*.go"))`, "fs.grep"},
		{"fs.readMany Date opts", `fs.readMany(["a.go"], new Date())`, "opts must be an options object"},
		{"fs.readMany plain object", `fs.readMany({ path: "a.go" })`, "first argument must be an array"},
		{"fs.readMany array opts", `fs.readMany(["a.go"], [])`, "opts must be an options object"},
		{"fs.readMany regexp opts", `fs.readMany(["a.go"], /a/)`, "opts must be an options object"},
		{"fs.grepMany plain object", `fs.grepMany({ pattern: "foo" })`, "first argument must be an array"},
		{"fs.grepMany item array glob", `fs.grepMany([{ pattern: "foo", glob: ["*.go"] }])`, "{*.go,*.ts}"},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:        dir,
				ReadOnly:   true,
				AllowShell: &allowFalse,
				Code:       tc.code,
			})
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.wantText) {
				t.Fatalf("%s expected TypeError containing %q, got: %q", tc.code, tc.wantText, res.Error)
			}
		})
	}

	// Valid brace glob syntax and valid batch calls continue to work.
	resValid := runCodeExec(ExecRequest{
		Cwd:        dir,
		ReadOnly:   true,
		AllowShell: &allowFalse,
		Code: `({
			globbed: fs.glob("{*.go,*.ts}", 10).length,
			grepped: fs.grep("foo", "{*.go,*.ts}", { maxHits: 10 }).length,
			readMany: fs.readMany(["a.go"], { numbered: true }).length,
			grepMany: fs.grepMany(["foo"], "{*.go,*.ts}").length,
		})`,
	})
	if resValid.Error != "" {
		t.Fatalf("valid search/glob/batch calls failed: %s", resValid.Error)
	}
	m := resValid.Result.(map[string]any)
	if m["globbed"] != int64(2) || m["grepped"] != int64(2) || m["readMany"] != int64(1) || m["grepMany"] != int64(1) {
		t.Fatalf("unexpected valid search/glob/batch results: %#v", m)
	}
}

func TestStrictGojaFileWriteReadAndSpawnArgs(t *testing.T) {
	dir := t.TempDir()
	const sampleSrc = "package demo\n\nfunc Alpha() int {\n\treturn 1\n}\n\nfunc Beta() int {\n\treturn 2\n}\n"
	samplePath := filepath.Join(dir, "sample.go")
	mustWriteFile(t, samplePath, sampleSrc)

	allowFalse := false
	allowTrue := true

	t.Run("fs.edit and fs.replaceAll strict validation", func(t *testing.T) {
		rejectCases := []struct {
			name      string
			code      string
			wantTexts []string
		}{
			{"edit positional regexp", `fs.edit("sample.go", /Alpha/g, "Gamma")`, []string{"TypeError", "fs.edit", "RegExp"}},
			{"replaceAll positional regexp", `fs.replaceAll("sample.go", /Alpha/g, "Gamma")`, []string{"TypeError", "fs.replaceAll", "RegExp"}},
			{"edit object regexp target", `fs.edit("sample.go", { target: /Alpha/, replacement: "Gamma" })`, []string{"TypeError", "fs.edit", "RegExp"}},
			{"replaceAll object regexp old", `fs.replaceAll("sample.go", { old: /Alpha/g, new: "Gamma" })`, []string{"TypeError", "fs.replaceAll", "RegExp"}},
			{"edit multi regexp find", `fs.edit("sample.go", [{ find: /Alpha/, replace: "Gamma" }])`, []string{"TypeError", "fs.edit", "RegExp"}},
			{"replaceAll multi regexp target", `fs.replaceAll("sample.go", [{ target: /Alpha/, replacement: "Gamma" }])`, []string{"TypeError", "fs.replaceAll", "RegExp"}},
			{"edit positional bool opts", `fs.edit("sample.go", "Alpha", "Gamma", true)`, []string{"TypeError", "fs.edit", "plain object"}},
			{"edit positional number opts", `fs.edit("sample.go", "Alpha", "Gamma", 1)`, []string{"TypeError", "fs.edit", "plain object"}},
			{"edit positional array opts", `fs.edit("sample.go", "Alpha", "Gamma", [])`, []string{"TypeError", "fs.edit", "plain object"}},
			{"edit positional regexp opts", `fs.edit("sample.go", "Alpha", "Gamma", /x/)`, []string{"TypeError", "fs.edit", "plain object"}},
			{"edit positional func opts", `fs.edit("sample.go", "Alpha", "Gamma", function() {})`, []string{"TypeError", "fs.edit", "plain object"}},
			{"edit object bad topOpts", `fs.edit("sample.go", { target: "Alpha", replacement: "Gamma" }, "bad")`, []string{"TypeError", "fs.edit", "plain object"}},
			{"replaceAll multi bad topOpts", `fs.replaceAll("sample.go", [{ target: "Alpha", replacement: "Gamma" }], 42)`, []string{"TypeError", "fs.replaceAll", "plain object"}},
			{"replaceAll multi non-plain string", `fs.replaceAll("sample.go", ["bad"])`, []string{"TypeError", "fs.replaceAll edit[0]", "plain object"}},
			{"replaceAll multi non-plain array", `fs.replaceAll("sample.go", [["Alpha", "Gamma"]])`, []string{"TypeError", "fs.replaceAll edit[0]", "plain object"}},
			{"replaceAll multi non-plain regexp", `fs.replaceAll("sample.go", [/Alpha/])`, []string{"TypeError", "fs.replaceAll edit[0]", "plain object"}},
			{"replaceAll multi non-plain null", `fs.replaceAll("sample.go", [null])`, []string{"TypeError", "fs.replaceAll edit[0]", "plain object"}},
			{"replaceAll empty multi array", `fs.replaceAll("sample.go", [])`, []string{"TypeError", "fs.replaceAll"}},
		}
		for _, tc := range rejectCases {
			t.Run(tc.name, func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:        dir,
					AllowShell: &allowFalse,
					Code:       tc.code,
				})
				for _, want := range tc.wantTexts {
					if !strings.Contains(res.Error, want) {
						t.Fatalf("%s: expected error containing %q, got: %q", tc.code, want, res.Error)
					}
				}
				if got := string(mustReadFile(t, samplePath)); got != sampleSrc {
					t.Fatalf("%s: file was unexpectedly modified: %q", tc.code, got)
				}
			})
		}

		// fs.replaceAll runtime error prefixes must name fs.replaceAll, not fs.edit.
		for _, tc := range []struct {
			name string
			code string
			want string
		}{
			{"single unmatched", `fs.replaceAll("sample.go", "Missing", "X")`, "fs.replaceAll:"},
			{"multi unmatched", `fs.replaceAll("sample.go", [{ target: "Missing", replacement: "X" }])`, "fs.replaceAll: edit[0]"},
		} {
			t.Run("prefix_"+tc.name, func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:        dir,
					AllowShell: &allowFalse,
					Code:       tc.code,
				})
				if !strings.Contains(res.Error, tc.want) || strings.Contains(res.Error, "fs.edit:") {
					t.Fatalf("%s: expected error prefixed with %q (not fs.edit:), got: %q", tc.code, tc.want, res.Error)
				}
			})
		}
	})

	t.Run("fs.editLines strict validation", func(t *testing.T) {
		rejectCases := []struct {
			name     string
			code     string
			wantText string
		}{
			{"NaN startLine", `fs.editLines("sample.go", NaN, 2, "x")`, "startLine"},
			{"Infinity startLine", `fs.editLines("sample.go", Infinity, 2, "x")`, "startLine"},
			{"string startLine", `fs.editLines("sample.go", "1", 2, "x")`, "startLine"},
			{"float startLine", `fs.editLines("sample.go", 1.9, 2, "x")`, "startLine"},
			{"zero startLine", `fs.editLines("sample.go", 0, 2, "x")`, "startLine"},
			{"negative startLine", `fs.editLines("sample.go", -1, 2, "x")`, "startLine"},
			{"null startLine", `fs.editLines("sample.go", null, 2, "x")`, "startLine"},
			{"object startLine", `fs.editLines("sample.go", {}, 2, "x")`, "startLine"},
			{"NaN endLine", `fs.editLines("sample.go", 1, NaN, "x")`, "endLine"},
			{"string endLine", `fs.editLines("sample.go", 1, "2", "x")`, "endLine"},
			{"float endLine", `fs.editLines("sample.go", 1, 2.5, "x")`, "endLine"},
			{"zero endLine", `fs.editLines("sample.go", 1, 0, "x")`, "endLine"},
			{"negative endLine", `fs.editLines("sample.go", 1, -2, "x")`, "endLine"},
			{"bool opts", `fs.editLines("sample.go", 1, 1, "x", true)`, "plain object"},
			{"number opts", `fs.editLines("sample.go", 1, 1, "x", 10)`, "plain object"},
			{"string opts", `fs.editLines("sample.go", 1, 1, "x", "bad")`, "plain object"},
			{"array opts", `fs.editLines("sample.go", 1, 1, "x", [])`, "plain object"},
			{"regexp opts", `fs.editLines("sample.go", 1, 1, "x", /x/)`, "plain object"},
			{"function opts", `fs.editLines("sample.go", 1, 1, "x", function() {})`, "plain object"},
		}
		for _, tc := range rejectCases {
			t.Run(tc.name, func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:        dir,
					AllowShell: &allowFalse,
					Code:       tc.code,
				})
				if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, "fs.editLines") || !strings.Contains(res.Error, tc.wantText) {
					t.Fatalf("%s: expected TypeError naming fs.editLines and %q, got: %q", tc.code, tc.wantText, res.Error)
				}
				if got := string(mustReadFile(t, samplePath)); got != sampleSrc {
					t.Fatalf("%s: file was unexpectedly modified: %q", tc.code, got)
				}
			})
		}
	})

	t.Run("fs.readSmart, fs.readFnAt, and fs.readFn strict validation", func(t *testing.T) {
		rejectCases := []struct {
			name     string
			code     string
			wantFn   string
			wantText string
		}{
			{"readSmart number opts", `fs.readSmart("sample.go", 100)`, "fs.readSmart", "plain object"},
			{"readSmart bool opts", `fs.readSmart("sample.go", true)`, "fs.readSmart", "plain object"},
			{"readSmart string opts", `fs.readSmart("sample.go", "bad")`, "fs.readSmart", "plain object"},
			{"readSmart array opts", `fs.readSmart("sample.go", [])`, "fs.readSmart", "plain object"},
			{"readSmart regexp opts", `fs.readSmart("sample.go", /a/)`, "fs.readSmart", "plain object"},
			{"readSmart function opts", `fs.readSmart("sample.go", function() {})`, "fs.readSmart", "plain object"},
			{"readFnAt NaN line", `fs.readFnAt("sample.go", NaN)`, "fs.readFnAt", "line"},
			{"readFnAt string line", `fs.readFnAt("sample.go", "3")`, "fs.readFnAt", "line"},
			{"readFnAt float line", `fs.readFnAt("sample.go", 3.5)`, "fs.readFnAt", "line"},
			{"readFnAt zero line", `fs.readFnAt("sample.go", 0)`, "fs.readFnAt", "line"},
			{"readFnAt negative line", `fs.readFnAt("sample.go", -1)`, "fs.readFnAt", "line"},
			{"readFnAt null line", `fs.readFnAt("sample.go", null)`, "fs.readFnAt", "line"},
			{"readFnAt NaN maxLines", `fs.readFnAt("sample.go", 3, NaN)`, "fs.readFnAt", "maxLines"},
			{"readFnAt string maxLines", `fs.readFnAt("sample.go", 3, "10")`, "fs.readFnAt", "maxLines"},
			{"readFnAt float maxLines", `fs.readFnAt("sample.go", 3, 1.9)`, "fs.readFnAt", "maxLines"},
			{"readFnAt zero maxLines", `fs.readFnAt("sample.go", 3, 0)`, "fs.readFnAt", "maxLines"},
			{"readFnAt negative maxLines", `fs.readFnAt("sample.go", 3, -5)`, "fs.readFnAt", "maxLines"},
			{"readFnAt object maxLines", `fs.readFnAt("sample.go", 3, {})`, "fs.readFnAt", "maxLines"},
			{"readFn NaN maxLines", `fs.readFn("sample.go", "Alpha", NaN)`, "fs.readFn", "maxLines"},
			{"readFn string maxLines", `fs.readFn("sample.go", "Alpha", "10")`, "fs.readFn", "maxLines"},
			{"readFn float maxLines", `fs.readFn("sample.go", "Alpha", 2.5)`, "fs.readFn", "maxLines"},
			{"readFn zero maxLines", `fs.readFn("sample.go", "Alpha", 0)`, "fs.readFn", "maxLines"},
			{"readFn negative maxLines", `fs.readFn("sample.go", "Alpha", -1)`, "fs.readFn", "maxLines"},
			{"readFn array maxLines", `fs.readFn("sample.go", "Alpha", [10])`, "fs.readFn", "maxLines"},
		}
		for _, tc := range rejectCases {
			t.Run(tc.name, func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:        dir,
					ReadOnly:   true,
					AllowShell: &allowFalse,
					Code:       tc.code,
				})
				if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.wantFn) || !strings.Contains(res.Error, tc.wantText) {
					t.Fatalf("%s: expected TypeError naming %s and %q, got: %q", tc.code, tc.wantFn, tc.wantText, res.Error)
				}
			})
		}
	})

	t.Run("sh.spawn strict validation without spawning jobs", func(t *testing.T) {
		rejectCases := []struct {
			name     string
			code     string
			wantText string
		}{
			{"args array", `sh.spawn("go", ["build", "./..."])`, "not an args array"},
			{"string opts", `sh.spawn("echo hi", "bad")`, "plain object"},
			{"number opts", `sh.spawn("echo hi", 123)`, "plain object"},
			{"bool opts", `sh.spawn("echo hi", true)`, "plain object"},
			{"regexp opts", `sh.spawn("echo hi", /hi/)`, "plain object"},
			{"function opts", `sh.spawn("echo hi", function() {})`, "plain object"},
		}
		canonDir, _ := resolveCanonicalDir(dir)
		for _, tc := range rejectCases {
			t.Run(tc.name, func(t *testing.T) {
				before := len(globalJobs.List("", canonDir))
				res := runCodeExec(ExecRequest{
					Cwd:        dir,
					AllowShell: &allowTrue,
					Code:       tc.code,
				})
				if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, "sh.spawn") || !strings.Contains(res.Error, tc.wantText) {
					t.Fatalf("%s: expected TypeError naming sh.spawn and %q, got: %q", tc.code, tc.wantText, res.Error)
				}
				after := len(globalJobs.List("", canonDir))
				if after != before {
					t.Fatalf("%s: expected no job spawned (before=%d, after=%d)", tc.code, before, after)
				}
			})
		}
	})

	t.Run("valid null and undefined optional arguments accepted", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:        dir,
			AllowShell: &allowTrue,
			Code: `
				var rs1 = fs.readSmart("sample.go", null);
				var rs2 = fs.readSmart("sample.go", undefined);
				var rf1 = fs.readFn("sample.go", "Alpha", null);
				var rf2 = fs.readFn("sample.go", "Alpha", undefined);
				var rfa1 = fs.readFnAt("sample.go", 3, null);
				var rfa2 = fs.readFnAt("sample.go", 3, undefined);
				var e1 = fs.edit("sample.go", "return 1", "return 1", null);
				var e2 = fs.edit("sample.go", "return 1", "return 1", undefined);
				var r1 = fs.replaceAll("sample.go", "return 2", "return 2", null);
				var r2 = fs.replaceAll("sample.go", "return 2", "return 2", undefined);
				var el1 = fs.editLines("sample.go", 1, 1, "package demo", null);
				var el2 = fs.editLines("sample.go", 1, 1, "package demo", undefined);
				var j1 = sh.spawn("true", null);
				var j2 = sh.spawn("true", undefined);
				sh.wait(j1.jobId, 2000);
				sh.wait(j2.jobId, 2000);
				({
					rsOk: rs1.length > 0 && rs2.length > 0,
					rfOk: rf1.found && rf2.found,
					rfaOk: rfa1.found && rfa2.found,
					editOk: e1.ok && e2.ok && r1.ok && r2.ok && el1.ok && el2.ok,
					spawnOk: j1.jobId > 0 && j2.jobId > 0,
				});
			`,
		})
		if res.Error != "" {
			t.Fatalf("valid null/undefined optional args failed: %s", res.Error)
		}
		m := res.Result.(map[string]any)
		for _, k := range []string{"rsOk", "rfOk", "rfaOk", "editOk", "spawnOk"} {
			if m[k] != true {
				t.Fatalf("expected %s=true, got %#v", k, m)
			}
		}
	})
}

func TestFSExists(t *testing.T) {
	ws := t.TempDir()
	mustWriteFile(t, filepath.Join(ws, "present.txt"), "hello\n")
	if err := os.MkdirAll(filepath.Join(ws, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	mustWriteFile(t, filepath.Join(outside, "secret.txt"), "secret\n")
	hasInLink := os.Symlink(filepath.Join(ws, "present.txt"), filepath.Join(ws, "in_link.txt")) == nil
	hasDangling := os.Symlink(filepath.Join(ws, "does_not_exist.txt"), filepath.Join(ws, "dangling.txt")) == nil
	hasOutLink := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(ws, "out_link.txt")) == nil

	for _, readOnly := range []bool{true, false} {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: readOnly,
			Code: `({
				file: fs.exists("present.txt"),
				dir: fs.exists("subdir"),
				missing: fs.exists("nope.txt"),
				inLink: fs.exists("in_link.txt"),
				inLinkMatchesStat: fs.exists("in_link.txt") === fs.stat("in_link.txt").exists,
				dangling: fs.exists("dangling.txt"),
				danglingMatchesStat: fs.exists("dangling.txt") === fs.stat("dangling.txt").exists,
			})`,
		})
		if res.Error != "" {
			t.Fatalf("fs.exists (readOnly=%v) failed: %s", readOnly, res.Error)
		}
		m := res.Result.(map[string]any)
		if m["file"] != true || m["dir"] != true || m["missing"] != false {
			t.Fatalf("unexpected fs.exists result (readOnly=%v): %#v", readOnly, m)
		}
		if hasInLink && (m["inLink"] != true || m["inLinkMatchesStat"] != true) {
			t.Fatalf("expected in-workspace symlink fs.exists=true matching fs.stat (readOnly=%v), got %#v", readOnly, m)
		}
		if hasDangling && (m["dangling"] != false || m["danglingMatchesStat"] != true) {
			t.Fatalf("expected dangling symlink fs.exists=false matching fs.stat (readOnly=%v), got %#v", readOnly, m)
		}
	}
	if hasOutLink {
		r := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: `fs.exists("out_link.txt")`})
		if r.Error == "" || !strings.Contains(r.Error, "escapes") {
			t.Fatalf("expected escaping symlink error, got: %q", r.Error)
		}
	}

	// Staged (uncommitted) files are visible to fs.exists in code_exec.
	resStaged := runCodeExec(ExecRequest{
		Cwd:    ws,
		DryRun: true,
		Code: `
			var before = fs.exists("staged.txt");
			fs.write("staged.txt", "draft\n");
			var after = fs.exists("staged.txt");
			({ before: before, after: after });
		`,
	})
	if resStaged.Error != "" {
		t.Fatalf("staged fs.exists failed: %s", resStaged.Error)
	}
	mStaged := resStaged.Result.(map[string]any)
	if mStaged["before"] != false || mStaged["after"] != true {
		t.Fatalf("unexpected staged fs.exists result: %#v", mStaged)
	}

	// Containment and argument validation match fs.stat.
	for _, tc := range []struct {
		name string
		code string
		want string
	}{
		{"escape", `fs.exists("../outside.txt")`, "escapes"},
		{"empty", `fs.exists("   ")`, "TypeError"},
		{"null", `fs.exists(null)`, "TypeError"},
		{"undefined", `fs.exists(undefined)`, "TypeError"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: tc.code})
			if r.Error == "" || !strings.Contains(r.Error, tc.want) {
				t.Fatalf("expected error containing %q for %s, got: %q", tc.want, tc.code, r.Error)
			}
		})
	}
}

func TestGitLogCountAliasesAndUnknownOptionRejection(t *testing.T) {
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	mustWriteFile(t, filepath.Join(dir, "sample.go"), "package demo\n\nfunc Alpha() int { return 1 }\nfunc Beta() int { return Alpha() }\n")
	runGit("add", "sample.go")
	runGit("commit", "-m", "COMMIT_ONE")
	mustWriteFile(t, filepath.Join(dir, "sample.go"), "package demo\n\nfunc Alpha() int { return 2 }\nfunc Beta() int { return Alpha() }\n")
	runGit("add", "sample.go")
	runGit("commit", "-m", "COMMIT_TWO")
	mustWriteFile(t, filepath.Join(dir, "sample.go"), "package demo\n\nfunc Alpha() int { return 3 }\nfunc Beta() int { return Alpha() }\n")
	runGit("add", "sample.go")
	runGit("commit", "-m", "COMMIT_THREE")

	// Create a minimal zip archive for zip.* option validation checks.
	zf, err := os.Create(filepath.Join(dir, "bundle.zip"))
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	w, err := zw.Create("a.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("hello zip\n"))
	_ = zw.Close()
	_ = zf.Close()

	// 1. git.log accepts maxCount, limit, and count aliases (with n taking precedence).
	resAlias := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: `({
			maxCount: git.log({ maxCount: 1 }),
			limit: git.log({ limit: 1 }),
			count: git.log({ count: 2 }),
			nPrecedence: git.log({ n: 1, maxCount: 3 }),
			zipIncBin: zip.grep("bundle.zip", "hello", { includeBinary: true }).length,
		})`,
	})
	if resAlias.Error != "" {
		t.Fatalf("git.log aliases / zip.grep includeBinary failed: %s", resAlias.Error)
	}
	m := resAlias.Result.(map[string]any)
	for _, k := range []string{"maxCount", "limit", "nPrecedence"} {
		s, _ := m[k].(string)
		if !strings.Contains(s, "COMMIT_THREE") || strings.Contains(s, "COMMIT_TWO") {
			t.Fatalf("expected %s to return 1 commit (COMMIT_THREE only), got: %q", k, s)
		}
	}
	if s, _ := m["count"].(string); !strings.Contains(s, "COMMIT_THREE") || !strings.Contains(s, "COMMIT_TWO") || strings.Contains(s, "COMMIT_ONE") {
		t.Fatalf("expected count:2 to return 2 commits, got: %q", s)
	}
	if fmt.Sprint(m["zipIncBin"]) != "1" {
		t.Fatalf("expected zip.grep includeBinary to match 1 hit, got %#v", m["zipIncBin"])
	}

	// 2. Unknown options throw TypeError naming the unknown key(s) and valid keys.
	allowShell := true
	cases := []struct {
		name     string
		code     string
		readOnly bool
		wantKey  string
	}{
		{"git.log single unknown", `git.log({ bogus: 5 })`, true, `"bogus"`},
		{"git.log multi unknown sorted", `git.log({ zeta: 1, alpha: 2 })`, true, `unknown options "alpha", "zeta"`},
		{"git.diff unknown", `git.diff({ bogus: true })`, true, `"bogus"`},
		{"git.show unknown", `git.show({ bogus: true })`, true, `"bogus"`},
		{"fs.glob unknown", `fs.glob("*", { bogus: 5 })`, true, `"bogus"`},
		{"fs.list unknown", `fs.list(".", { bogus: 5 })`, true, `"bogus"`},
		{"fs.readSmart unknown", `fs.readSmart("sample.go", { bogus: 1 })`, true, `"bogus"`},
		{"fs.readMany opts unknown", `fs.readMany(["sample.go"], { bogus: true })`, true, `"bogus"`},
		{"fs.readMany item unknown", `fs.readMany([{ path: "sample.go", bogus: 1 }])`, true, `"bogus"`},
		{"fs.grep unknown", `fs.grep("Alpha", { bogus: 1 })`, true, `"bogus"`},
		{"fs.grepFn unknown", `fs.grepFn("Alpha", { bogus: 1 })`, true, `"bogus"`},
		{"fs.findSymbol unknown", `fs.findSymbol("Alpha", { bogus: 1 })`, true, `"bogus"`},
		{"fs.callers unknown", `fs.callers("Alpha", { bogus: 1 })`, true, `"bogus"`},
		{"fs.grepMany opts unknown", `fs.grepMany(["Alpha"], { bogus: 1 })`, true, `"bogus"`},
		{"fs.grepMany item unknown", `fs.grepMany([{ pattern: "Alpha", bogus: 1 }])`, true, `"bogus"`},
		{"zip.list unknown", `zip.list("bundle.zip", { bogus: 1 })`, true, `"bogus"`},
		{"zip.read unknown", `zip.read("bundle.zip", "a.txt", { bogus: 1 })`, true, `"bogus"`},
		{"zip.grep unknown", `zip.grep("bundle.zip", "hello", { bogus: 1 })`, true, `"bogus"`},
		{"fs.edit opts unknown", `fs.edit("sample.go", "return 3", "return 3", { bogus: true })`, false, `"bogus"`},
		{"fs.edit spec unknown", `fs.edit("sample.go", { target: "return 3", replacement: "return 3", bogus: true })`, false, `"bogus"`},
		{"fs.editLines opts unknown", `fs.editLines("sample.go", 1, 1, "package demo", { bogus: true })`, false, `"bogus"`},
		{"sh.run unknown", `sh.run("echo hi", { autoPrint: false })`, false, `"autoPrint"`},
		{"sh.parallel detachAfterMs rejected", `sh.parallel(["echo hi"], { detachAfterMs: 100 })`, false, `"detachAfterMs"`},
		{"sh.check unknown", `sh.check("echo hi", { bogus: 1 })`, false, `"bogus"`},
		{"sh.checkAll detachAfterMs rejected", `sh.checkAll(["echo hi"], { detachAfterMs: 100 })`, false, `"detachAfterMs"`},
		{"sh.spawn unknown", `sh.spawn("true", { bogus: 1 })`, false, `"bogus"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := runCodeExec(ExecRequest{Cwd: dir, ReadOnly: tc.readOnly, AllowShell: &allowShell, Code: tc.code})
			if r.Error == "" || !strings.Contains(r.Error, "TypeError") || !strings.Contains(r.Error, tc.wantKey) || !strings.Contains(r.Error, "valid:") {
				t.Fatalf("expected TypeError mentioning %s and valid keys for %s, got: %q", tc.wantKey, tc.code, r.Error)
			}
		})
	}
}

func TestStrictOptionValueTypeErrorValidation(t *testing.T) {
	dir := t.TempDir()
	const initialContent = "package demo\n\nconst A = Foo\nconst B = Foo\nconst C = Foo\n"
	targetFile := filepath.Join(dir, "sample.go")
	mustWriteFile(t, targetFile, initialContent)

	// 1. fs.edit and fs.replaceAll must reject invalid expectCount / maxReplacements with TypeError
	// and leave the target file untouched on disk.
	editRejects := []struct {
		name    string
		code    string
		wantFn  string
		wantKey string
	}{
		{"fs.edit maxReplacements string", `fs.edit("sample.go", "Foo", "Bar", { replaceAll: true, maxReplacements: "1" })`, "fs.edit", "maxReplacements"},
		{"fs.edit maxReplacements zero", `fs.edit("sample.go", "Foo", "Bar", { replaceAll: true, maxReplacements: 0 })`, "fs.edit", "maxReplacements"},
		{"fs.edit maxReplacements neg", `fs.edit("sample.go", "Foo", "Bar", { replaceAll: true, maxReplacements: -1 })`, "fs.edit", "maxReplacements"},
		{"fs.edit maxReplacements float", `fs.edit("sample.go", "Foo", "Bar", { replaceAll: true, maxReplacements: 1.5 })`, "fs.edit", "maxReplacements"},
		{"fs.edit maxReplacements NaN", `fs.edit("sample.go", "Foo", "Bar", { replaceAll: true, maxReplacements: NaN })`, "fs.edit", "maxReplacements"},
		{"fs.edit expectCount zero", `fs.edit("sample.go", "Foo", "Bar", { replaceAll: true, expectCount: 0 })`, "fs.edit", "expectCount"},
		{"fs.edit expectCount string", `fs.edit("sample.go", "Foo", "Bar", { replaceAll: true, expectCount: "1" })`, "fs.edit", "expectCount"},
		{"fs.edit spec object maxReplacements zero", `fs.edit("sample.go", { target: "Foo", replacement: "Bar", replaceAll: true, maxReplacements: 0 })`, "fs.edit", "maxReplacements"},
		{"fs.replaceAll single maxReplacements string", `fs.replaceAll("sample.go", "Foo", "Bar", { maxReplacements: "1" })`, "fs.replaceAll", "maxReplacements"},
		{"fs.replaceAll single expectCount zero", `fs.replaceAll("sample.go", "Foo", "Bar", { expectCount: 0 })`, "fs.replaceAll", "expectCount"},
		{"fs.replaceAll multi-file maxReplacements zero", `fs.replaceAll(["sample.go"], "Foo", "Bar", { maxReplacements: 0 })`, "fs.replaceAll", "maxReplacements"},
	}
	for _, tc := range editRejects {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{Cwd: dir, Code: tc.code})
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.wantFn) || !strings.Contains(res.Error, tc.wantKey) {
				t.Fatalf("%s expected TypeError mentioning %q and %q, got: %q", tc.code, tc.wantFn, tc.wantKey, res.Error)
			}
			gotBytes, err := os.ReadFile(targetFile)
			if err != nil {
				t.Fatal(err)
			}
			if string(gotBytes) != initialContent {
				t.Fatalf("%s mutated target file on disk: got %q, want %q", tc.code, string(gotBytes), initialContent)
			}
		})
	}

	// 2. fs.grep and fs.glob must reject invalid numeric and string-slice options with TypeError.
	searchRejects := []struct {
		name    string
		code    string
		wantFn  string
		wantKey string
	}{
		{"fs.grep maxHits zero", `fs.grep("Foo", { maxHits: 0 })`, "fs.grep", "maxHits"},
		{"fs.grep maxHits string", `fs.grep("Foo", { maxHits: "1" })`, "fs.grep", "maxHits"},
		{"fs.grep maxLines zero", `fs.grep("Foo", { maxLines: 0 })`, "fs.grep", "maxLines"},
		{"fs.grep ignore number", `fs.grep("Foo", { ignore: 123 })`, "fs.grep", "ignore"},
		{"fs.grep ignore regexp", `fs.grep("Foo", { ignore: /foo/ })`, "fs.grep", "ignore"},
		{"fs.grep ignore bad array element", `fs.grep("Foo", { ignore: ["ok", 123] })`, "fs.grep", "ignore"},
		{"fs.glob maxFiles zero", `fs.glob("*.go", { maxFiles: 0 })`, "fs.glob", "maxFiles"},
		{"fs.glob maxFiles string", `fs.glob("*.go", { maxFiles: "5" })`, "fs.glob", "maxFiles"},
		{"fs.glob ignore number", `fs.glob("*.go", { ignore: 123 })`, "fs.glob", "ignore"},
		{"fs.glob ignore bad array element", `fs.glob("*.go", { ignore: [false] })`, "fs.glob", "ignore"},
	}
	for _, tc := range searchRejects {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{Cwd: dir, ReadOnly: true, Code: tc.code})
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.wantFn) || !strings.Contains(res.Error, tc.wantKey) {
				t.Fatalf("%s expected TypeError mentioning %q and %q, got: %q", tc.code, tc.wantFn, tc.wantKey, res.Error)
			}
		})
	}

	// 3. git.diff, git.log, git.show must reject invalid path/paths and numeric options with TypeError.
	if _, err := exec.LookPath("git"); err == nil {
		runGit := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			cmd.Env = append(cmd.Environ(),
				"GIT_AUTHOR_NAME=Test",
				"GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=Test",
				"GIT_COMMITTER_EMAIL=test@example.com",
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
			}
		}
		runGit("init")
		runGit("add", "sample.go")
		runGit("commit", "-m", "INIT")

		gitRejects := []struct {
			name    string
			code    string
			wantFn  string
			wantKey string
		}{
			{"git.diff path number", `git.diff({ path: 123 })`, "git.diff", "path"},
			{"git.diff paths regexp", `git.diff({ paths: /foo/ })`, "git.diff", "paths"},
			{"git.diff maxLines zero", `git.diff({ maxLines: 0 })`, "git.diff", "maxLines"},
			{"git.log path number", `git.log({ path: 123 })`, "git.log", "path"},
			{"git.log paths regexp", `git.log({ paths: /foo/ })`, "git.log", "paths"},
			{"git.log paths bad elem", `git.log({ paths: ["sample.go", 42] })`, "git.log", "paths"},
			{"git.log n zero", `git.log({ n: 0 })`, "git.log", "n"},
			{"git.log limit string", `git.log({ limit: "2" })`, "git.log", "limit"},
			{"git.show path number", `git.show({ path: 123 })`, "git.show", "path"},
			{"git.show paths regexp", `git.show({ paths: /foo/ })`, "git.show", "paths"},
			{"git.show maxLines zero", `git.show({ maxLines: 0 })`, "git.show", "maxLines"},
		}
		for _, tc := range gitRejects {
			t.Run(tc.name, func(t *testing.T) {
				res := runCodeExec(ExecRequest{Cwd: dir, ReadOnly: true, Code: tc.code})
				if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.wantFn) || !strings.Contains(res.Error, tc.wantKey) {
					t.Fatalf("%s expected TypeError mentioning %q and %q, got: %q", tc.code, tc.wantFn, tc.wantKey, res.Error)
				}
			})
		}
	}

	// 4. sh.check and sh.run accept 0 for non-negative options and reject negatives/strings with TypeError.
	allowShell := true
	resShellZero := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Code: `({
			chk: sh.check("echo ok", { tailLines: 0, contextLines: 0, detachAfterMs: 0 }).ok,
			run: sh.run("echo ok", { detachAfterMs: 0 }).ok,
		})`,
	})
	if resShellZero.Error != "" {
		t.Fatalf("expected sh.check/sh.run with zero non-negative options to succeed, got: %s", resShellZero.Error)
	}
	shellRejects := []struct {
		name    string
		code    string
		wantFn  string
		wantKey string
	}{
		{"sh.check tailLines neg", `sh.check("echo ok", { tailLines: -1 })`, "sh.check", "tailLines"},
		{"sh.check tailLines string", `sh.check("echo ok", { tailLines: "0" })`, "sh.check", "tailLines"},
		{"sh.check contextLines neg", `sh.check("echo ok", { contextLines: -1 })`, "sh.check", "contextLines"},
		{"sh.check detachAfterMs neg", `sh.check("echo ok", { detachAfterMs: -1 })`, "sh.check", "detachAfterMs"},
		{"sh.check detachAfterMs string", `sh.check("echo ok", { detachAfterMs: "100" })`, "sh.check", "detachAfterMs"},
		{"sh.check maxMatches zero", `sh.check("echo ok", { maxMatches: 0 })`, "sh.check", "maxMatches"},
		{"sh.run detachAfterMs neg", `sh.run("echo ok", { detachAfterMs: -1 })`, "sh.run", "detachAfterMs"},
		{"sh.run detachAfterMs string", `sh.run("echo ok", { detachAfterMs: "0" })`, "sh.run", "detachAfterMs"},
		{"sh.run head zero", `sh.run("echo ok", { head: 0 })`, "sh.run", "head"},
	}
	for _, tc := range shellRejects {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{Cwd: dir, AllowShell: &allowShell, Code: tc.code})
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.wantFn) || !strings.Contains(res.Error, tc.wantKey) {
				t.Fatalf("%s expected TypeError mentioning %q and %q, got: %q", tc.code, tc.wantFn, tc.wantKey, res.Error)
			}
		})
	}
}

func TestStrictOptBoolOptStringAndStringArrayValidation(t *testing.T) {
	dir := t.TempDir()
	const initialContent = "package demo\n\nfunc Alpha() int {\n\treturn 1\n}\n\nconst A = Foo\nconst B = Foo\n"
	targetFile := filepath.Join(dir, "sample.go")
	mustWriteFile(t, targetFile, initialContent)

	// 1. Stringified booleans and non-string options on fs.edit / fs.editLines must throw TypeError
	// and leave the target file completely untouched on disk.
	writeRejects := []struct {
		name    string
		code    string
		wantFn  string
		wantKey string
	}{
		{"fs.edit replaceAll string false", `fs.edit("sample.go", "Foo", "Bar", { replaceAll: "false" })`, "fs.edit", "replaceAll"},
		{"fs.edit all string false", `fs.edit("sample.go", "Foo", "Bar", { all: "false" })`, "fs.edit", "all"},
		{"fs.edit wholeWord string false", `fs.edit("sample.go", "Foo", "Bar", { wholeWord: "false" })`, "fs.edit", "wholeWord"},
		{"fs.edit optional number", `fs.edit("sample.go", "Foo", "Bar", { optional: 1 })`, "fs.edit", "optional"},
		{"fs.edit soft string false", `fs.edit("sample.go", "Foo", "Bar", { soft: "false" })`, "fs.edit", "soft"},
		{"fs.editLines soft string false", `fs.editLines("sample.go", 1, 1, "package demo", { soft: "false" })`, "fs.editLines", "soft"},
		{"fs.editLines expectStart number", `fs.editLines("sample.go", 1, 1, "package demo", { expectStart: 123 })`, "fs.editLines", "expectStart"},
		{"fs.editLines expectEnd object", `fs.editLines("sample.go", 1, 1, "package demo", { expectEnd: {} })`, "fs.editLines", "expectEnd"},
	}
	for _, tc := range writeRejects {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{Cwd: dir, Code: tc.code})
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.wantFn) || !strings.Contains(res.Error, tc.wantKey) || strings.Contains(res.Error, "unknown option") || (!strings.Contains(res.Error, "must be a boolean") && !strings.Contains(res.Error, "must be a string")) {
				t.Fatalf("%s expected strict boolean/string TypeError mentioning %q and %q, got: %q", tc.code, tc.wantFn, tc.wantKey, res.Error)
			}
			gotBytes, err := os.ReadFile(targetFile)
			if err != nil {
				t.Fatal(err)
			}
			if string(gotBytes) != initialContent {
				t.Fatalf("%s mutated target file on disk: got %q, want %q", tc.code, string(gotBytes), initialContent)
			}
		})
	}

	// 2. Read-only fs.* and search option type rejections.
	readRejects := []struct {
		name    string
		code    string
		wantFn  string
		wantKey string
	}{
		{"fs.list recursive string false", `fs.list(".", { recursive: "false" })`, "fs.list", "recursive"},
		{"fs.readSmart symbols string false", `fs.readSmart("sample.go", { symbols: "false" })`, "fs.readSmart", "symbols"},
		{"fs.readSmart optional number", `fs.readSmart("sample.go", { optional: 0 })`, "fs.readSmart", "optional"},
		{"fs.readMany numbered string false", `fs.readMany(["sample.go"], { numbered: "false" })`, "fs.readMany", "numbered"},
		{"fs.readMany optional string false", `fs.readMany(["sample.go"], { optional: "false" })`, "fs.readMany", "optional"},
		{"fs.readMany item path number", `fs.readMany([{ path: 123 }])`, "fs.readMany", "path"},
		{"fs.readMany item numbered string", `fs.readMany([{ path: "sample.go", numbered: "false" }])`, "fs.readMany", "numbered"},
		{"fs.grep ignoreCase string false", `fs.grep("Foo", { ignoreCase: "false" })`, "fs.grep", "ignoreCase"},
		{"fs.grep caseInsensitive number", `fs.grep("Foo", { caseInsensitive: 1 })`, "fs.grep", "caseInsensitive"},
		{"fs.findSymbol includeText string false", `fs.findSymbol("Foo", { includeText: "false" })`, "fs.findSymbol", "includeText"},
		{"zip.grep includeBinary string false", `zip.grep("a.zip", "Foo", { includeBinary: "false" })`, "zip.grep", "includeBinary"},
		{"zip.read encoding number", `zip.read("a.zip", "x.txt", { encoding: 123 })`, "zip.read", "encoding"},
		{"fs.grep flags number", `fs.grep("Foo", { flags: 123 })`, "fs.grep", "flags"},
		{"fs.grepMany item ignoreCase string", `fs.grepMany([{ pattern: "Foo", ignoreCase: "false" }])`, "fs.grepMany", "ignoreCase"},
		{"fs.grepMany item flags number", `fs.grepMany([{ pattern: "Foo", flags: 123 }])`, "fs.grepMany", "flags"},
		{"fs.grepMany item name object", `fs.grepMany([{ pattern: "Foo", name: {} }])`, "fs.grepMany", "name"},
	}
	for _, tc := range readRejects {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{Cwd: dir, ReadOnly: true, Code: tc.code})
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.wantFn) || !strings.Contains(res.Error, tc.wantKey) || strings.Contains(res.Error, "unknown option") || (!strings.Contains(res.Error, "must be a boolean") && !strings.Contains(res.Error, "must be a string")) {
				t.Fatalf("%s expected strict boolean/string TypeError mentioning %q and %q, got: %q", tc.code, tc.wantFn, tc.wantKey, res.Error)
			}
		})
	}

	// 3. git.* option type rejections (must fail with TypeError before spawning git).
	gitRejects := []struct {
		name    string
		code    string
		wantFn  string
		wantKey string
	}{
		{"git.diff stat string false", `git.diff({ stat: "false" })`, "git.diff", "stat"},
		{"git.diff staged string false", `git.diff({ staged: "false" })`, "git.diff", "staged"},
		{"git.diff cached number", `git.diff({ cached: 1 })`, "git.diff", "cached"},
		{"git.log rev number", `git.log({ rev: 123 })`, "git.log", "rev"},
		{"git.log ref object", `git.log({ ref: {} })`, "git.log", "ref"},
		{"git.log grep number", `git.log({ grep: 123 })`, "git.log", "grep"},
		{"git.log author boolean", `git.log({ author: true })`, "git.log", "author"},
		{"git.log since number", `git.log({ since: 2026 })`, "git.log", "since"},
		{"git.log stat string false", `git.log({ stat: "false" })`, "git.log", "stat"},
		{"git.log patch string false", `git.log({ patch: "false" })`, "git.log", "patch"},
		{"git.log oneline string false", `git.log({ oneline: "false" })`, "git.log", "oneline"},
		{"git.show rev number", `git.show({ rev: 123 })`, "git.show", "rev"},
		{"git.show ref array", `git.show({ ref: ["HEAD"] })`, "git.show", "ref"},
		{"git.show stat string false", `git.show({ stat: "false" })`, "git.show", "stat"},
		{"git.show patch string false", `git.show({ patch: "false" })`, "git.show", "patch"},
	}
	for _, tc := range gitRejects {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{Cwd: dir, ReadOnly: true, Code: tc.code})
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.wantFn) || !strings.Contains(res.Error, tc.wantKey) || strings.Contains(res.Error, "unknown option") || (!strings.Contains(res.Error, "must be a boolean") && !strings.Contains(res.Error, "must be a string")) {
				t.Fatalf("%s expected strict boolean/string TypeError mentioning %q and %q, got: %q", tc.code, tc.wantFn, tc.wantKey, res.Error)
			}
		})
	}

	// 4. sh.* option type rejections.
	allowShell := true
	shellRejects := []struct {
		name    string
		code    string
		wantFn  string
		wantKey string
	}{
		{"sh.run stdin number", `sh.run("echo ok", { stdin: 123 })`, "sh.run", "stdin"},
		{"sh.run print string false", `sh.run("echo ok", { print: "false" })`, "sh.run", "print"},
		{"sh.check stdin object", `sh.check("echo ok", { stdin: {} })`, "sh.check", "stdin"},
		{"sh.spawn stdin number", `sh.spawn("echo ok", { stdin: 123 })`, "sh.spawn", "stdin"},
	}
	for _, tc := range shellRejects {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{Cwd: dir, AllowShell: &allowShell, Code: tc.code})
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.wantFn) || !strings.Contains(res.Error, tc.wantKey) || strings.Contains(res.Error, "unknown option") || (!strings.Contains(res.Error, "must be a boolean") && !strings.Contains(res.Error, "must be a string")) {
				t.Fatalf("%s expected strict boolean/string TypeError mentioning %q and %q, got: %q", tc.code, tc.wantFn, tc.wantKey, res.Error)
			}
		})
	}

	// 5. Non-string array elements in fs.readMany, fs.readSmart, and fs.readFn must throw TypeError
	// naming the function and offending index, while null/undefined placeholders remain allowed.
	arrayRejects := []struct {
		name    string
		code    string
		wantFn  string
		wantIdx string
	}{
		{"fs.readMany object without path", `fs.readMany(["sample.go", {}])`, "fs.readMany", "1"},
		{"fs.readMany number element", `fs.readMany([null, "sample.go", 123])`, "fs.readMany", "2"},
		{"fs.readSmart object element", `fs.readSmart(["sample.go", {}])`, "fs.readSmart", "1"},
		{"fs.readSmart number element", `fs.readSmart([null, undefined, 123])`, "fs.readSmart", "2"},
		{"fs.readFn object element", `fs.readFn("sample.go", ["Alpha", {}])`, "fs.readFn", "1"},
		{"fs.readFn number element", `fs.readFn("sample.go", [null, undefined, 123])`, "fs.readFn", "2"},
	}
	for _, tc := range arrayRejects {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{Cwd: dir, ReadOnly: true, Code: tc.code})
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.wantFn) || !strings.Contains(res.Error, tc.wantIdx) {
				t.Fatalf("%s expected TypeError mentioning %q and index %q, got: %q", tc.code, tc.wantFn, tc.wantIdx, res.Error)
			}
		})
	}

	// Verify null and undefined array elements still succeed in fs.readMany, fs.readSmart, and fs.readFn.
	resNullish := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: `({
			many: fs.readMany([null, "sample.go", undefined]).length,
			smart: fs.readSmart([null, "sample.go", undefined]).indexOf("Alpha") >= 0,
			fnLen: fs.readFn("sample.go", [null, "Alpha", undefined]).length,
		})`,
	})
	if resNullish.Error != "" {
		t.Fatalf("expected null/undefined array elements to remain valid, got: %s", resNullish.Error)
	}
}

func TestStrictConsoleTailAndPreviewLimits(t *testing.T) {
	dir := t.TempDir()

	invalidLimits := []struct {
		name string
		expr string
	}{
		{"zero", `0`},
		{"negative", `-1`},
		{"float", `1.5`},
		{"NaN", `NaN`},
		{"Infinity", `Infinity`},
		{"string", `"5"`},
		{"object", `{}`},
		{"array", `[5]`},
		{"boolean", `true`},
		{"boxed_number", `new Number(5)`},
	}

	for _, tc := range invalidLimits {
		t.Run("console.tail_"+tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:      dir,
				ReadOnly: true,
				Code:     `console.tail(` + tc.expr + `);`,
			})
			wantSubstr := "console.tail(n?): n must be a positive finite integer"
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, wantSubstr) {
				t.Fatalf("console.tail(%s) expected TypeError containing %q, got: %q", tc.expr, wantSubstr, res.Error)
			}
		})

		t.Run("preview_"+tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:      dir,
				ReadOnly: true,
				Code:     `preview("hello world", ` + tc.expr + `);`,
			})
			wantSubstr := "preview(val, maxChars?): maxChars must be a positive finite integer"
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, wantSubstr) {
				t.Fatalf("preview(%s) expected TypeError containing %q, got: %q", tc.expr, wantSubstr, res.Error)
			}
		})
	}

	// Verify omitted, undefined, null, and positive integer limits preserve expected behavior.
	resValid := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: `
			for (var i = 1; i <= 25; i++) {
				console.debug("line-" + i);
			}
			var longStr = "x".repeat(250);
			({
				tailOmitted: console.tail().split("\n").length,
				tailUndefined: console.tail(undefined).split("\n").length,
				tailNull: console.tail(null).split("\n").length,
				tailPos: console.tail(3),
				previewNoArgs: preview(),
				previewOmitted: preview(longStr),
				previewUndefined: preview(longStr, undefined),
				previewNull: preview(longStr, null),
				previewPos: preview(longStr, 30),
				previewClampedLow: preview(longStr, 5),
			});
		`,
	})
	if resValid.Error != "" {
		t.Fatalf("valid console.tail / preview calls failed: %s", resValid.Error)
	}
	m := resValid.Result.(map[string]any)
	for _, k := range []string{"tailOmitted", "tailUndefined", "tailNull"} {
		if m[k] != int64(20) {
			t.Fatalf("expected %s=20, got %#v", k, m[k])
		}
	}
	if m["tailPos"] != "line-23\nline-24\nline-25" {
		t.Fatalf("unexpected console.tail(3) result: %#v", m["tailPos"])
	}
	if m["previewNoArgs"] != "" {
		t.Fatalf("expected preview() to return empty string, got %#v", m["previewNoArgs"])
	}
	wantDefaultPreview := strings.Repeat("x", 200) + "... [+50 chars]"
	for _, k := range []string{"previewOmitted", "previewUndefined", "previewNull"} {
		if m[k] != wantDefaultPreview {
			t.Fatalf("expected %s=%q, got %#v", k, wantDefaultPreview, m[k])
		}
	}
	if want30 := strings.Repeat("x", 30) + "... [+220 chars]"; m["previewPos"] != want30 {
		t.Fatalf("expected preview(longStr, 30)=%q, got %#v", want30, m["previewPos"])
	}
	if want20 := strings.Repeat("x", 20) + "... [+230 chars]"; m["previewClampedLow"] != want20 {
		t.Fatalf("expected preview(longStr, 5) clamped to 20=%q, got %#v", want20, m["previewClampedLow"])
	}
}

func TestHostOptionAliasesAndZipReadArity(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "sample.txt"), "line1\nline2\nline3\n")

	// 1. fs.editLines accepts optional as an alias for soft, prefers soft when both are passed,
	// and validates both option types.
	t.Run("fs.editLines_optional_alias", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:    dir,
			DryRun: true,
			Code: `({
				optMismatch: fs.editLines("sample.txt", 1, 1, "changed", { expectStart: "NOPE", optional: true }),
				softWinsTrue: fs.editLines("sample.txt", 1, 1, "changed", { expectStart: "NOPE", soft: true, optional: false }),
				optRange: fs.editLines("sample.txt", 10, 12, "changed", { optional: true }),
			})`,
		})
		if res.Error != "" {
			t.Fatalf("fs.editLines optional alias failed: %s", res.Error)
		}
		m := res.Result.(map[string]any)
		for _, k := range []string{"optMismatch", "softWinsTrue", "optRange"} {
			entry, ok := m[k].(map[string]any)
			if !ok || entry["ok"] != false || entry["changed"] != false {
				t.Fatalf("expected %s to return soft failure object, got %#v", k, m[k])
			}
		}

		// Canonical soft:false takes precedence over optional:true (must throw).
		resSoftFalse := runCodeExec(ExecRequest{
			Cwd:    dir,
			DryRun: true,
			Code:   `fs.editLines("sample.txt", 1, 1, "changed", { expectStart: "NOPE", soft: false, optional: true })`,
		})
		if !strings.Contains(resSoftFalse.Error, "expectStart") {
			t.Fatalf("expected soft:false to override optional:true and throw expectStart error, got: %q", resSoftFalse.Error)
		}

		// Invalid optional type must throw TypeError even when soft is also provided.
		for _, tc := range []struct {
			name string
			code string
		}{
			{"optional_string", `fs.editLines("sample.txt", 1, 1, "changed", { optional: "true" })`},
			{"soft_and_bad_optional", `fs.editLines("sample.txt", 1, 1, "changed", { soft: true, optional: "true" })`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := runCodeExec(ExecRequest{Cwd: dir, DryRun: true, Code: tc.code})
				if !strings.Contains(r.Error, "TypeError") || !strings.Contains(r.Error, "optional") || !strings.Contains(r.Error, "must be a boolean") {
					t.Fatalf("%s expected TypeError for optional boolean, got: %q", tc.code, r.Error)
				}
			})
		}
	})

	// 2. git.log accepts max alias, prefers canonical count keys, clamps to 500, and validates types.
	t.Run("git.log_max_alias", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git binary not available")
		}
		repo := t.TempDir()
		runGit := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = repo
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, out)
			}
		}
		runGit("init")
		runGit("config", "user.email", "test@example.com")
		runGit("config", "user.name", "Test User")
		mustWriteFile(t, filepath.Join(repo, "a.txt"), "v1\n")
		runGit("add", "a.txt")
		runGit("commit", "-m", "LOG_ONE")
		mustWriteFile(t, filepath.Join(repo, "a.txt"), "v2\n")
		runGit("add", "a.txt")
		runGit("commit", "-m", "LOG_TWO")
		mustWriteFile(t, filepath.Join(repo, "a.txt"), "v3\n")
		runGit("add", "a.txt")
		runGit("commit", "-m", "LOG_THREE")

		res := runCodeExec(ExecRequest{
			Cwd:      repo,
			ReadOnly: true,
			Code: `({
				maxOne: git.log({ max: 1 }),
				maxTwo: git.log({ max: 2 }),
				nWins: git.log({ n: 1, max: 3 }),
				clamped: git.log({ max: 9999 }),
			})`,
		})
		if res.Error != "" {
			t.Fatalf("git.log max alias failed: %s", res.Error)
		}
		m := res.Result.(map[string]any)
		for _, k := range []string{"maxOne", "nWins"} {
			s, _ := m[k].(string)
			if !strings.Contains(s, "LOG_THREE") || strings.Contains(s, "LOG_TWO") {
				t.Fatalf("expected %s to return 1 commit (LOG_THREE), got: %q", k, s)
			}
		}
		if s, _ := m["maxTwo"].(string); !strings.Contains(s, "LOG_THREE") || !strings.Contains(s, "LOG_TWO") || strings.Contains(s, "LOG_ONE") {
			t.Fatalf("expected max:2 to return 2 commits, got: %q", s)
		}
		if s, _ := m["clamped"].(string); !strings.Contains(s, "LOG_THREE") || !strings.Contains(s, "LOG_ONE") {
			t.Fatalf("expected clamped max:9999 to return all 3 commits, got: %q", s)
		}

		for _, tc := range []struct {
			name string
			code string
		}{
			{"max_string", `git.log({ max: "5" })`},
			{"max_zero", `git.log({ max: 0 })`},
			{"n_and_bad_max", `git.log({ n: 1, max: "5" })`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := runCodeExec(ExecRequest{Cwd: repo, ReadOnly: true, Code: tc.code})
				if !strings.Contains(r.Error, "TypeError") || !strings.Contains(r.Error, "max") {
					t.Fatalf("%s expected TypeError mentioning max, got: %q", tc.code, r.Error)
				}
			})
		}
	})

	// 3. zip.read rejects a non-nullish 4th positional argument when the 3rd argument is an options object,
	// while treating null/undefined as omitted.
	t.Run("zip.read_fourth_arg_with_opts_object", func(t *testing.T) {
		zf, err := os.Create(filepath.Join(dir, "arity.zip"))
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(zf)
		w, err := zw.Create("lines.txt")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("one\ntwo\nthree\nfour\n"))
		_ = zw.Close()
		_ = zf.Close()

		for _, tc := range []struct {
			name string
			code string
		}{
			{"opts_with_int_4th", `zip.read("arity.zip", "lines.txt", { startLine: 1 }, 2)`},
			{"opts_with_zero_4th", `zip.read("arity.zip", "lines.txt", { startLine: 1, endLine: 2 }, 0)`},
			{"opts_with_string_4th", `zip.read("arity.zip", "lines.txt", { encoding: "utf8" }, "2")`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := runCodeExec(ExecRequest{Cwd: dir, ReadOnly: true, Code: tc.code})
				if !strings.Contains(r.Error, "TypeError") || !strings.Contains(r.Error, "fourth argument") {
					t.Fatalf("%s expected TypeError mentioning fourth argument, got: %q", tc.code, r.Error)
				}
			})
		}

		resValid := runCodeExec(ExecRequest{
			Cwd:      dir,
			ReadOnly: true,
			Code: `({
				nullFourth: zip.read("arity.zip", "lines.txt", { startLine: 1, endLine: 2 }, null),
				undefFourth: zip.read("arity.zip", "lines.txt", { startLine: 2, endLine: 3 }, undefined),
				positional: zip.read("arity.zip", "lines.txt", 1, 2),
				nullStartEnd: zip.read("arity.zip", "lines.txt", undefined, 2),
			})`,
		})
		if resValid.Error != "" {
			t.Fatalf("expected null/undefined 4th arg and positional zip.read to succeed, got: %s", resValid.Error)
		}
		m := resValid.Result.(map[string]any)
		if m["nullFourth"] != "one\ntwo" || m["undefFourth"] != "two\nthree" || m["positional"] != "one\ntwo" || m["nullStartEnd"] != "one\ntwo" {
			t.Fatalf("unexpected zip.read results: %#v", m)
		}
	})
}

func TestMultiAliasSiblingValidationAndPrecedence(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "a.txt"), "Alpha\nalpha\nBeta\nGamma\n")
	mustWriteFile(t, filepath.Join(dir, "b.txt"), "Alpha two\nBeta two\n")

	zf, err := os.Create(filepath.Join(dir, "sample.zip"))
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	for name, body := range map[string]string{
		"a.txt": "Alpha\nalpha\nBeta\n",
		"b.txt": "Gamma\nDelta\n",
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	_ = zw.Close()
	_ = zf.Close()

	// 1. Read-only fs, batch, and zip APIs reject malformed secondary aliases even when canonical primary is valid.
	t.Run("fs_batch_zip_malformed_sibling_aliases", func(t *testing.T) {
		cases := []struct {
			name    string
			code    string
			wantKey string
		}{
			{"fs.grep_maxHits_bad_limit", `fs.grep("Alpha", { maxHits: 5, limit: "bad" })`, "limit"},
			{"fs.grep_glob_bad_dir", `fs.grep("Alpha", { glob: "*.txt", dir: 123 })`, "dir"},
			{"fs.grep_ignoreCase_bad_caseInsensitive", `fs.grep("Alpha", { ignoreCase: true, caseInsensitive: "no" })`, "caseInsensitive"},
			{"fs.glob_maxFiles_bad_limit", `fs.glob("**/*", { maxFiles: 5, limit: "bad" })`, "limit"},
			{"fs.glob_maxDepth_bad_depth", `fs.glob("**/*", { maxDepth: 2, depth: 0 })`, "depth"},
			{"fs.list_maxFiles_bad_max", `fs.list(".", { maxFiles: 5, max: "bad" })`, "max"},
			{"fs.list_maxDepth_bad_depth", `fs.list(".", { maxDepth: 2, depth: "bad" })`, "depth"},
			{"fs.read_startLine_bad_start", `fs.read("a.txt", { startLine: 1, start: "bad" })`, "start"},
			{"fs.read_endLine_bad_end", `fs.read("a.txt", { endLine: 2, end: "bad" })`, "end"},
			{"fs.readLines_startLine_bad_start", `fs.readLines("a.txt", { startLine: 1, start: "bad" })`, "start"},
			{"fs.readLines_endLine_bad_end", `fs.readLines("a.txt", { endLine: 2, end: "bad" })`, "end"},
			{"fs.readMany_top_startLine_bad_start", `fs.readMany(["a.txt"], { startLine: 1, start: "bad" })`, "start"},
			{"fs.readMany_top_endLine_bad_end", `fs.readMany(["a.txt"], { endLine: 2, end: "bad" })`, "end"},
			{"fs.readMany_top_maxBytesPerFile_bad_maxBytes", `fs.readMany(["a.txt"], { maxBytesPerFile: 100, maxBytes: "bad" })`, "maxBytes"},
			{"fs.readMany_item_startLine_bad_start", `fs.readMany([{ path: "a.txt", startLine: 1, start: "bad" }])`, "start"},
			{"fs.readMany_item_endLine_bad_end", `fs.readMany([{ path: "a.txt", endLine: 2, end: "bad" }])`, "end"},
			{"fs.grepMany_top_maxHits_bad_limit", `fs.grepMany(["Alpha"], { maxHitsPerPattern: 5, limit: "bad" })`, "limit"},
			{"fs.grepMany_top_glob_bad_dir", `fs.grepMany(["Alpha"], { glob: "*.txt", dir: 123 })`, "dir"},
			{"fs.grepMany_top_ignoreCase_bad_caseInsensitive", `fs.grepMany(["Alpha"], { ignoreCase: true, caseInsensitive: "bad" })`, "caseInsensitive"},
			{"fs.grepMany_item_ignoreCase_bad_caseInsensitive", `fs.grepMany([{ pattern: "Alpha", ignoreCase: true, caseInsensitive: "bad" }])`, "caseInsensitive"},
			{"fs.grepMany_item_glob_bad_dir", `fs.grepMany([{ pattern: "Alpha", glob: "*.txt", dir: 123 }])`, "dir"},
			{"fs.grepMany_item_maxHits_bad_limit", `fs.grepMany([{ pattern: "Alpha", maxHits: 5, limit: "bad" }])`, "limit"},
			{"zip.list_maxEntries_bad_limit", `zip.list("sample.zip", { maxEntries: 5, limit: "bad" })`, "limit"},
			{"zip.list_glob_bad_pattern", `zip.list("sample.zip", { glob: "*.txt", pattern: 123 })`, "pattern"},
			{"zip.grep_maxHits_bad_limit", `zip.grep("sample.zip", "Alpha", { maxHits: 5, limit: "bad" })`, "limit"},
			{"zip.grep_ignoreCase_bad_caseInsensitive", `zip.grep("sample.zip", "Alpha", { ignoreCase: true, caseInsensitive: "bad" })`, "caseInsensitive"},
			{"zip.read_startLine_bad_start", `zip.read("sample.zip", "a.txt", { startLine: 1, start: "bad" })`, "start"},
			{"zip.read_endLine_bad_end", `zip.read("sample.zip", "a.txt", { endLine: 2, end: "bad" })`, "end"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				r := runCodeExec(ExecRequest{Cwd: dir, ReadOnly: true, Code: tc.code})
				if !strings.Contains(r.Error, "TypeError") || !strings.Contains(r.Error, tc.wantKey) {
					t.Fatalf("%s expected TypeError mentioning %q, got: %q", tc.code, tc.wantKey, r.Error)
				}
			})
		}

		// Valid dual aliases succeed and preserve canonical precedence.
		resValid := runCodeExec(ExecRequest{
			Cwd:      dir,
			ReadOnly: true,
			Code: `({
				grepOne: fs.grep("Alpha", { maxHits: 1, limit: 5 }).length,
				grepCaseSensitive: fs.grep("Alpha", { glob: "a.txt", dir: "b.txt", ignoreCase: false, caseInsensitive: true }).length,
				globOne: fs.glob("*.txt", { maxFiles: 1, limit: 5 }).length,
				listOne: fs.list(".", { maxFiles: 1, max: 5 }).length,
				readRange: fs.read("a.txt", { startLine: 2, start: 1, endLine: 2, end: 4 }),
				readManyItem: fs.readMany([{ path: "a.txt", startLine: 3, start: 1, endLine: 3, end: 4 }], { startLine: 1, start: 2, maxBytesPerFile: 1024, maxBytes: 10 })[0].text,
				grepManyItem: fs.grepMany([{ pattern: "Alpha", glob: "a.txt", dir: "b.txt", ignoreCase: false, caseInsensitive: true, maxHits: 1, limit: 5 }])[0].count,
				zipListOne: zip.list("sample.zip", { maxEntries: 1, limit: 5 }).length,
				zipGrepCase: zip.grep("sample.zip", "Alpha", { ignoreCase: false, caseInsensitive: true, maxHits: 1, limit: 5 }).length,
				zipReadRange: zip.read("sample.zip", "a.txt", { startLine: 2, start: 1, endLine: 2, end: 3 }),
			})`,
		})
		if resValid.Error != "" {
			t.Fatalf("valid dual-alias fs/batch/zip calls failed: %s", resValid.Error)
		}
		m := resValid.Result.(map[string]any)
		if m["grepOne"] != int64(1) || m["grepCaseSensitive"] != int64(1) || m["globOne"] != int64(1) || m["listOne"] != int64(1) {
			t.Fatalf("unexpected canonical precedence counts: %#v", m)
		}
		if m["readRange"] != "alpha" || m["readManyItem"] != "Beta" || m["grepManyItem"] != int64(1) {
			t.Fatalf("unexpected canonical precedence read/grepMany results: %#v", m)
		}
		if m["zipListOne"] != int64(1) || m["zipGrepCase"] != int64(1) || m["zipReadRange"] != "alpha" {
			t.Fatalf("unexpected canonical precedence zip results: %#v", m)
		}
	})

	// 2. fs.edit and fs.replaceAll reject malformed sibling aliases in opts and spec objects.
	t.Run("fs_edit_and_replaceAll_malformed_sibling_aliases", func(t *testing.T) {
		cases := []struct {
			name    string
			code    string
			wantSub string
		}{
			{"fs.edit_replaceAll_bad_all", `fs.edit("a.txt", "Alpha", "One", { replaceAll: true, all: "bad" })`, "all"},
			{"fs.replaceAll_replaceAll_bad_all", `fs.replaceAll("a.txt", "Alpha", "One", { replaceAll: true, all: "bad" })`, "all"},
			{"fs.edit_spec_target_bad_old_regexp", `fs.edit("a.txt", { target: "Alpha", old: /bad/, replacement: "One" })`, fsEditRegExpHint},
			{"fs.edit_spec_target_bad_old_empty", `fs.edit("a.txt", { target: "Alpha", old: "", replacement: "One" })`, "target cannot be empty"},
			{"fs.edit_spec_target_bad_find_object", `fs.edit("a.txt", { target: "Alpha", find: { x: 1 }, replacement: "One" })`, "must be a string, not an object"},
			{"fs.edit_spec_replacement_bad_new_object", `fs.edit("a.txt", { target: "Alpha", replacement: "One", new: { x: 1 } })`, "JSON.stringify(...)"},
			{"fs.edit_spec_replacement_bad_replace_array", `fs.edit("a.txt", { target: "Alpha", replacement: "One", replace: ["x"] })`, `.join("\n")`},
			{"fs.replaceAll_spec_target_bad_old", `fs.replaceAll("a.txt", { target: "Alpha", old: /bad/, replacement: "One" })`, fsEditRegExpHint},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				r := runCodeExec(ExecRequest{Cwd: dir, DryRun: true, Code: tc.code})
				if !strings.Contains(r.Error, "TypeError") || !strings.Contains(r.Error, tc.wantSub) {
					t.Fatalf("%s expected TypeError containing %q, got: %q", tc.code, tc.wantSub, r.Error)
				}
			})
		}

		resValid := runCodeExec(ExecRequest{
			Cwd:    dir,
			DryRun: true,
			Code: `({
				specPrecedence: fs.edit("a.txt", { target: "Alpha", old: "Beta", replacement: "ONE", new: "TWO", replaceAll: false, all: true }),
				after: fs.read("a.txt"),
			})`,
		})
		if resValid.Error != "" {
			t.Fatalf("valid dual-alias fs.edit failed: %s", resValid.Error)
		}
		m := resValid.Result.(map[string]any)
		after, _ := m["after"].(string)
		if !strings.HasPrefix(after, "ONE\nalpha\nBeta\n") {
			t.Fatalf("expected canonical target/replacement precedence, got: %q", after)
		}
	})

	// 3. sh.run, sh.parallel, sh.check, and sh.checkAll reject malformed secondary aliases.
	t.Run("shell_malformed_sibling_aliases", func(t *testing.T) {
		allowShell := true
		cases := []struct {
			name    string
			code    string
			wantKey string
		}{
			{"sh.run_head_bad_headLines", `sh.run("echo hi", { head: 5, headLines: "bad" })`, "headLines"},
			{"sh.run_tail_bad_tailLines", `sh.run("echo hi", { tail: 5, tailLines: 0 })`, "tailLines"},
			{"sh.run_grep_bad_filter", `sh.run("echo hi", { grep: "hi", filter: 123 })`, "filter"},
			{"sh.parallel_head_bad_headLines", `sh.parallel(["echo hi"], { head: 5, headLines: "bad" })`, "headLines"},
			{"sh.parallel_grep_bad_filter", `sh.parallel(["echo hi"], { grep: "hi", filter: 123 })`, "filter"},
			{"sh.check_filter_bad_grep", `sh.check("echo hi", { filter: "hi", grep: 123 })`, "grep"},
			{"sh.check_maxMatches_bad_limit", `sh.check("echo hi", { maxMatches: 5, limit: "bad" })`, "limit"},
			{"sh.check_tailLines_bad_tail", `sh.check("echo hi", { tailLines: 5, tail: -1 })`, "tail"},
			{"sh.check_contextLines_bad_context", `sh.check("echo hi", { contextLines: 2, context: "bad" })`, "context"},
			{"sh.checkAll_maxMatches_bad_limit", `sh.checkAll(["echo hi"], { maxMatches: 5, limit: "bad" })`, "limit"},
			{"sh.checkAll_contextLines_bad_context", `sh.checkAll(["echo hi"], { contextLines: 2, context: "bad" })`, "context"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				r := runCodeExec(ExecRequest{Cwd: dir, AllowShell: &allowShell, Code: tc.code})
				if !strings.Contains(r.Error, "TypeError") || !strings.Contains(r.Error, tc.wantKey) {
					t.Fatalf("%s expected TypeError mentioning %q, got: %q", tc.code, tc.wantKey, r.Error)
				}
			})
		}

		resValid := runCodeExec(ExecRequest{
			Cwd:        dir,
			AllowShell: &allowShell,
			Code: `({
				runHead: sh.run("printf 'one\\ntwo\\nthree\\n'", { head: 1, headLines: 3, grep: "one|two", filter: "three" }).stdout.trim(),
				checkRes: sh.check("printf 'ok\\n'", { filter: "ok", grep: "nope", maxMatches: 1, limit: 5, tailLines: 1, tail: 5, contextLines: 0, context: 2 }).ok,
			})`,
		})
		if resValid.Error != "" {
			t.Fatalf("valid dual-alias shell calls failed: %s", resValid.Error)
		}
		m := resValid.Result.(map[string]any)
		runHead, _ := m["runHead"].(string)
		if !strings.HasPrefix(runHead, "one\n") || strings.Contains(runHead, "two") || strings.Contains(runHead, "three") || m["checkRes"] != true {
			t.Fatalf("unexpected shell canonical precedence results: %#v", m)
		}
	})

	// 4. git.diff, git.log, and git.show reject malformed sibling aliases including path/paths.
	t.Run("git_malformed_sibling_aliases", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git binary not available")
		}
		repo := t.TempDir()
		runGit := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = repo
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, out)
			}
		}
		runGit("init")
		runGit("config", "user.email", "test@example.com")
		runGit("config", "user.name", "Test User")
		mustWriteFile(t, filepath.Join(repo, "a.txt"), "v1\n")
		runGit("add", "a.txt")
		runGit("commit", "-m", "FIRST_COMMIT")
		mustWriteFile(t, filepath.Join(repo, "a.txt"), "v2\n")
		runGit("add", "a.txt")
		runGit("commit", "-m", "SECOND_COMMIT")

		cases := []struct {
			name    string
			code    string
			wantKey string
		}{
			{"git.diff_staged_bad_cached", `git.diff({ staged: false, cached: "bad" })`, "cached"},
			{"git.diff_path_bad_paths", `git.diff({ path: "a.txt", paths: 123 })`, "paths"},
			{"git.log_rev_bad_ref", `git.log({ rev: "HEAD", ref: 123 })`, "ref"},
			{"git.log_path_bad_paths", `git.log({ path: "a.txt", paths: 123 })`, "paths"},
			{"git.show_rev_bad_ref", `git.show({ rev: "HEAD", ref: 123 })`, "ref"},
			{"git.show_path_bad_paths", `git.show({ path: "a.txt", paths: 123 })`, "paths"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				r := runCodeExec(ExecRequest{Cwd: repo, ReadOnly: true, Code: tc.code})
				if !strings.Contains(r.Error, "TypeError") || !strings.Contains(r.Error, tc.wantKey) {
					t.Fatalf("%s expected TypeError mentioning %q, got: %q", tc.code, tc.wantKey, r.Error)
				}
			})
		}

		resValid := runCodeExec(ExecRequest{
			Cwd:      repo,
			ReadOnly: true,
			Code: `({
				logRevWins: git.log({ n: 1, max: 3, rev: "HEAD~1", ref: "HEAD", path: "a.txt", paths: ["a.txt"] }),
				showRevWins: git.show({ rev: "HEAD~1", ref: "HEAD", stat: true, path: "a.txt", paths: ["a.txt"] }),
				diffOk: git.diff({ staged: false, cached: true, path: "a.txt", paths: ["a.txt"] }),
			})`,
		})
		if resValid.Error != "" {
			t.Fatalf("valid dual-alias git calls failed: %s", resValid.Error)
		}
		m := resValid.Result.(map[string]any)
		if s, _ := m["logRevWins"].(string); !strings.Contains(s, "FIRST_COMMIT") || strings.Contains(s, "SECOND_COMMIT") {
			t.Fatalf("expected canonical rev:HEAD~1 to win over ref:HEAD in git.log, got: %q", s)
		}
		if s, _ := m["showRevWins"].(string); !strings.Contains(s, "FIRST_COMMIT") || strings.Contains(s, "SECOND_COMMIT") {
			t.Fatalf("expected canonical rev:HEAD~1 to win over ref:HEAD in git.show, got: %q", s)
		}
	})
}

func TestStagedEditUnmarshalJSONAliasValidation(t *testing.T) {
	t.Run("rejects_malformed_and_null_sibling_aliases", func(t *testing.T) {
		cases := []struct {
			name    string
			payload string
			wantSub string
		}{
			{"target_with_bad_old", `{"path":"a.txt","target":"Alpha","old":123,"replacement":"Beta"}`, `"old"`},
			{"target_with_null_old", `{"path":"a.txt","target":"Alpha","old":null,"replacement":"Beta"}`, `"old"`},
			{"target_with_bad_find", `{"path":"a.txt","target":"Alpha","find":true,"replacement":"Beta"}`, `"find"`},
			{"target_with_null_find", `{"path":"a.txt","target":"Alpha","find":null,"replacement":"Beta"}`, `"find"`},
			{"replacement_with_bad_new", `{"path":"a.txt","target":"Alpha","replacement":"Beta","new":123}`, `"new"`},
			{"replacement_with_null_new", `{"path":"a.txt","target":"Alpha","replacement":"Beta","new":null}`, `"new"`},
			{"replacement_with_bad_replace", `{"path":"a.txt","target":"Alpha","replacement":"Beta","replace":[]}`, `"replace"`},
			{"replacement_with_null_replace", `{"path":"a.txt","target":"Alpha","replacement":"Beta","replace":null}`, `"replace"`},
			{"replaceAll_with_bad_all", `{"path":"a.txt","target":"Alpha","replacement":"Beta","replaceAll":true,"all":"bad"}`, `"all"`},
			{"replaceAll_with_null_all", `{"path":"a.txt","target":"Alpha","replacement":"Beta","replaceAll":true,"all":null}`, `"all"`},
			{"null_replaceAll", `{"path":"a.txt","target":"Alpha","replacement":"Beta","replaceAll":null}`, `"replaceAll"`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var edit StagedEdit
				err := json.Unmarshal([]byte(tc.payload), &edit)
				if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("%s expected error mentioning %s, got: %v", tc.name, tc.wantSub, err)
				}
			})
		}
	})

	t.Run("canonical_precedence_for_valid_dual_aliases", func(t *testing.T) {
		var edit StagedEdit
		payload := `{"path":"a.txt","target":"PrimaryT","old":"OldT","find":"FindT","replacement":"PrimaryR","new":"NewR","replace":"RepR","replaceAll":false,"all":true}`
		if err := json.Unmarshal([]byte(payload), &edit); err != nil {
			t.Fatalf("unexpected error for valid dual aliases: %v", err)
		}
		if edit.Target != "PrimaryT" || edit.Replacement != "PrimaryR" || edit.ReplaceAll != false {
			t.Fatalf("expected canonical precedence (PrimaryT, PrimaryR, false), got: %+v", edit)
		}

		var editFallback StagedEdit
		payloadFallback := `{"path":"a.txt","old":"OldT","find":"FindT","new":"NewR","replace":"RepR","all":true}`
		if err := json.Unmarshal([]byte(payloadFallback), &editFallback); err != nil {
			t.Fatalf("unexpected error for valid secondary aliases: %v", err)
		}
		if editFallback.Target != "OldT" || editFallback.Replacement != "NewR" || editFallback.ReplaceAll != true {
			t.Fatalf("expected secondary alias precedence (OldT, NewR, true), got: %+v", editFallback)
		}
	})

	t.Run("rejects_null_integer_fields", func(t *testing.T) {
		cases := []struct {
			name    string
			payload string
			wantSub string
		}{
			{"null_startLine", `{"path":"a.txt","startLine":null,"endLine":2,"replacement":"Beta"}`, `field "startLine" must not be null`},
			{"null_startLine_with_target", `{"path":"a.txt","target":"Alpha","startLine":null,"replacement":"Beta"}`, `field "startLine" must not be null`},
			{"null_endLine", `{"path":"a.txt","startLine":1,"endLine":null,"replacement":"Beta"}`, `field "endLine" must not be null`},
			{"null_expectCount", `{"path":"a.txt","target":"Alpha","replacement":"Beta","expectCount":null}`, `field "expectCount" must not be null`},
			{"null_maxReplacements", `{"path":"a.txt","target":"Alpha","replacement":"Beta","maxReplacements":null}`, `field "maxReplacements" must not be null`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var edit StagedEdit
				err := json.Unmarshal([]byte(tc.payload), &edit)
				if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("%s expected error mentioning %q, got: %v", tc.name, tc.wantSub, err)
				}
			})
		}
	})

	t.Run("rejects_cross_mode_options", func(t *testing.T) {
		cases := []struct {
			name    string
			payload string
			wantSub string
		}{
			// Line-range mode rejecting target-mode options (including false/zero values).
			{"line_range_with_replaceAll_true", `{"path":"a.txt","startLine":1,"endLine":2,"replacement":"X","replaceAll":true}`, `"replaceAll"`},
			{"line_range_with_replaceAll_false", `{"path":"a.txt","startLine":1,"endLine":2,"replacement":"X","replaceAll":false}`, `"replaceAll"`},
			{"line_range_with_all_false", `{"path":"a.txt","startLine":1,"endLine":2,"replacement":"X","all":false}`, `"all"`},
			{"line_range_with_wholeWord_false", `{"path":"a.txt","startLine":1,"endLine":2,"replacement":"X","wholeWord":false}`, `"wholeWord"`},
			{"line_range_with_expectCount_zero", `{"path":"a.txt","startLine":1,"endLine":2,"replacement":"X","expectCount":0}`, `"expectCount"`},
			{"line_range_with_maxReplacements_zero", `{"path":"a.txt","startLine":1,"endLine":2,"replacement":"X","maxReplacements":0}`, `"maxReplacements"`},
			// Target mode rejecting line-range options (including empty string values and target aliases).
			{"target_with_expectStart", `{"path":"a.txt","target":"Alpha","replacement":"Beta","expectStart":"Alpha"}`, `"expectStart"`},
			{"target_with_expectStart_empty", `{"path":"a.txt","target":"Alpha","replacement":"Beta","expectStart":""}`, `"expectStart"`},
			{"target_with_expectEnd_empty", `{"path":"a.txt","target":"Alpha","replacement":"Beta","expectEnd":""}`, `"expectEnd"`},
			{"old_with_expectStart", `{"path":"a.txt","old":"Alpha","replacement":"Beta","expectStart":"Alpha"}`, `"expectStart"`},
			{"find_with_expectEnd", `{"path":"a.txt","find":"Alpha","replacement":"Beta","expectEnd":"Alpha"}`, `"expectEnd"`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var edit StagedEdit
				err := json.Unmarshal([]byte(tc.payload), &edit)
				if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("%s expected error mentioning %s, got: %v", tc.name, tc.wantSub, err)
				}
			})
		}
	})
}

func TestGitDiffRevAndRefOption(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	mustWriteFile(t, filepath.Join(repo, "a.txt"), "v1\n")
	runGit("add", "a.txt")
	runGit("commit", "-m", "c1")
	mustWriteFile(t, filepath.Join(repo, "a.txt"), "v2\n")
	runGit("add", "a.txt")
	runGit("commit", "-m", "c2")

	res := runCodeExec(ExecRequest{
		Cwd:      repo,
		ReadOnly: true,
		Code:     `({ byRev: git.diff({ rev: "HEAD~1..HEAD", path: "a.txt" }), byRefStat: git.diff({ ref: "HEAD~1..HEAD", stat: true }) })`,
	})
	if res.Error != "" {
		t.Fatalf("git.diff rev/ref failed: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	if byRev, _ := m["byRev"].(string); !strings.Contains(byRev, "-v1") || !strings.Contains(byRev, "+v2") {
		t.Fatalf("unexpected rev diff: %q", byRev)
	}
	if byRefStat, _ := m["byRefStat"].(string); !strings.Contains(byRefStat, "a.txt") {
		t.Fatalf("unexpected ref stat diff: %q", byRefStat)
	}

	// Leading dash flag injection and malformed sibling alias must be rejected.
	for _, tc := range []struct{ code, wantSub string }{
		{`git.diff({ rev: "--no-index" })`, "cannot start with '-'"},
		{`git.diff({ rev: "HEAD~1..HEAD", ref: 123 })`, "ref"},
	} {
		bad := runCodeExec(ExecRequest{Cwd: repo, ReadOnly: true, Code: tc.code})
		if bad.Error == "" || !strings.Contains(bad.Error, tc.wantSub) {
			t.Fatalf("%s: expected error containing %q, got %q", tc.code, tc.wantSub, bad.Error)
		}
	}
}

func TestRejectInvalidLineRangesAndExtraGitShowArgs(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "notes.txt"), "line1\nline2\nline3\n")

	zf, err := os.Create(filepath.Join(dir, "bundle.zip"))
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	w, err := zw.Create("notes.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("line1\nline2\nline3\n"))
	_ = zw.Close()
	_ = zf.Close()

	allowFalse := false

	t.Run("rejects_zero_negative_and_inverted_bounds", func(t *testing.T) {
		rejectCases := []struct {
			name     string
			code     string
			wantText string
		}{
			// fs.read positional & options
			{"fs.read zero start", `fs.read("notes.txt", 0, 2)`, "fs.read"},
			{"fs.read neg start", `fs.read("notes.txt", -1, 2)`, "fs.read"},
			{"fs.read zero end", `fs.read("notes.txt", 1, 0)`, "fs.read"},
			{"fs.read neg end", `fs.read("notes.txt", 1, -2)`, "fs.read"},
			{"fs.read null start zero end", `fs.read("notes.txt", null, 0)`, "fs.read"},
			{"fs.read null start neg end", `fs.read("notes.txt", undefined, -1)`, "fs.read"},
			{"fs.read inverted positional", `fs.read("notes.txt", 3, 2)`, "cannot be greater than endLine"},
			{"fs.read opts zero start", `fs.read("notes.txt", { startLine: 0, endLine: 2 })`, "startLine"},
			{"fs.read opts neg start alias", `fs.read("notes.txt", { start: -2, end: 2 })`, "start"},
			{"fs.read opts zero end", `fs.read("notes.txt", { endLine: 0 })`, "endLine"},
			{"fs.read opts neg end alias", `fs.read("notes.txt", { end: -1 })`, "end"},
			{"fs.read opts inverted", `fs.read("notes.txt", { startLine: 4, endLine: 2 })`, "cannot be greater than endLine"},
			{"fs.read opts alias inverted", `fs.read("notes.txt", { start: 3, end: 1 })`, "cannot be greater than endLine"},

			// fs.readLines positional & options
			{"fs.readLines zero start", `fs.readLines("notes.txt", 0, 2)`, "fs.readLines"},
			{"fs.readLines neg start", `fs.readLines("notes.txt", -3, 2)`, "fs.readLines"},
			{"fs.readLines zero end", `fs.readLines("notes.txt", 1, 0)`, "fs.readLines"},
			{"fs.readLines neg end", `fs.readLines("notes.txt", 1, -1)`, "fs.readLines"},
			{"fs.readLines inverted positional", `fs.readLines("notes.txt", 3, 1)`, "cannot be greater than endLine"},
			{"fs.readLines opts zero start", `fs.readLines("notes.txt", { startLine: 0 })`, "startLine"},
			{"fs.readLines opts neg end", `fs.readLines("notes.txt", { endLine: -1 })`, "endLine"},
			{"fs.readLines opts inverted", `fs.readLines("notes.txt", { startLine: 5, endLine: 2 })`, "cannot be greater than endLine"},

			// zip.read positional & options
			{"zip.read zero start", `zip.read("bundle.zip", "notes.txt", 0, 2)`, "zip.read"},
			{"zip.read neg start", `zip.read("bundle.zip", "notes.txt", -1, 2)`, "zip.read"},
			{"zip.read zero end", `zip.read("bundle.zip", "notes.txt", 1, 0)`, "zip.read"},
			{"zip.read neg end", `zip.read("bundle.zip", "notes.txt", 1, -2)`, "zip.read"},
			{"zip.read null start zero end", `zip.read("bundle.zip", "notes.txt", null, 0)`, "zip.read"},
			{"zip.read inverted positional", `zip.read("bundle.zip", "notes.txt", 3, 2)`, "cannot be greater than endLine"},
			{"zip.read opts zero start", `zip.read("bundle.zip", "notes.txt", { startLine: 0, endLine: 2 })`, "startLine"},
			{"zip.read opts neg start alias", `zip.read("bundle.zip", "notes.txt", { start: -1 })`, "start"},
			{"zip.read opts zero end", `zip.read("bundle.zip", "notes.txt", { endLine: 0 })`, "endLine"},
			{"zip.read opts neg end", `zip.read("bundle.zip", "notes.txt", { end: -3 })`, "end"},
			{"zip.read opts inverted", `zip.read("bundle.zip", "notes.txt", { startLine: 4, endLine: 2 })`, "cannot be greater than endLine"},

			// fs.readMany top-level, item-level, and partial-override inversions + non-positive
			{"fs.readMany top zero start", `fs.readMany(["notes.txt"], { startLine: 0 })`, "startLine"},
			{"fs.readMany top neg end", `fs.readMany(["notes.txt"], { endLine: -1 })`, "endLine"},
			{"fs.readMany top inverted", `fs.readMany(["notes.txt"], { startLine: 3, endLine: 2 })`, "cannot be greater than endLine"},
			{"fs.readMany top inverted empty items", `fs.readMany([], { start: 5, end: 1 })`, "cannot be greater than endLine"},
			{"fs.readMany item zero start", `fs.readMany([{ path: "notes.txt", startLine: 0 }])`, "startLine"},
			{"fs.readMany item neg end", `fs.readMany([{ path: "notes.txt", endLine: -2 }])`, "endLine"},
			{"fs.readMany item inverted", `fs.readMany([{ path: "notes.txt", startLine: 4, endLine: 2 }])`, "cannot be greater than endLine"},
			{"fs.readMany item overrides endLine below top startLine", `fs.readMany([{ path: "notes.txt", endLine: 2 }], { startLine: 4 })`, "cannot be greater than endLine"},
			{"fs.readMany item overrides startLine above top endLine", `fs.readMany([{ path: "notes.txt", startLine: 5 }], { endLine: 2 })`, "cannot be greater than endLine"},
		}
		for _, tc := range rejectCases {
			t.Run(tc.name, func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:        dir,
					ReadOnly:   true,
					AllowShell: &allowFalse,
					Code:       tc.code,
				})
				if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.wantText) {
					t.Fatalf("%s: expected TypeError containing %q, got err=%q result=%v", tc.code, tc.wantText, res.Error, res.Result)
				}
			})
		}
	})

	t.Run("preserves_valid_bounds_nullish_defaults_and_past_eof", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:        dir,
			ReadOnly:   true,
			AllowShell: &allowFalse,
			Code: `({
				readNullStart: fs.read("notes.txt", null, 2),
				readPastEOF: fs.read("notes.txt", 10, 20),
				readLinesNullStart: fs.readLines("notes.txt", undefined, 2),
				readLinesPastEOF: fs.readLines("notes.txt", 10, 20),
				zipOnlyEnd: zip.read("bundle.zip", "notes.txt", { endLine: 2 }),
				zipNullStart: zip.read("bundle.zip", "notes.txt", null, 2),
				zipPastEOF: zip.read("bundle.zip", "notes.txt", 10, 20),
				manyOnlyEnd: fs.readMany(["notes.txt"], { endLine: 2 })[0].text,
				manyOverrideValid: fs.readMany([{ path: "notes.txt", startLine: 2, endLine: 3 }], { startLine: 1, endLine: 2 })[0].text,
				manyPastEOF: fs.readMany(["notes.txt"], { startLine: 10, endLine: 20 })[0].text,
			})`,
		})
		if res.Error != "" {
			t.Fatalf("valid boundary calls failed: %s", res.Error)
		}
		m := res.Result.(map[string]any)
		want := map[string]string{
			"readNullStart":      "line1\nline2",
			"readPastEOF":        "",
			"readLinesNullStart": "1: line1\n2: line2",
			"readLinesPastEOF":   "",
			"zipOnlyEnd":         "line1\nline2",
			"zipNullStart":       "line1\nline2",
			"zipPastEOF":         "",
			"manyOnlyEnd":        "line1\nline2",
			"manyOverrideValid":  "line2\nline3",
			"manyPastEOF":        "",
		}
		for k, w := range want {
			if got, _ := m[k].(string); got != w {
				t.Errorf("%s = %q, want %q", k, got, w)
			}
		}
	})

	t.Run("git.show_rejects_trailing_arg_after_options_object", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git binary not available")
		}
		runGit := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			cmd.Env = append(cmd.Environ(),
				"GIT_AUTHOR_NAME=Test",
				"GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=Test",
				"GIT_COMMITTER_EMAIL=test@example.com",
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
			}
		}
		runGit("init")
		runGit("add", "notes.txt")
		runGit("commit", "-m", "INIT_COMMIT")

		// Trailing non-nullish second arguments after an options object must throw TypeError.
		for _, tc := range []struct {
			name string
			code string
		}{
			{"string_second_arg", `git.show({ stat: true }, "HEAD")`},
			{"object_second_arg", `git.show({ stat: true }, { patch: true })`},
			{"number_second_arg", `git.show({ stat: true }, 1)`},
			{"bool_second_arg", `git.show({ stat: true }, false)`},
			{"array_second_arg", `git.show({ stat: true }, ["notes.txt"])`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:        dir,
					ReadOnly:   true,
					AllowShell: &allowFalse,
					Code:       tc.code,
				})
				if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, "cannot pass a second argument") {
					t.Fatalf("%s: expected TypeError about second argument, got err=%q", tc.code, res.Error)
				}
			})
		}

		// Trailing undefined or null second argument must still be accepted.
		resValid := runCodeExec(ExecRequest{
			Cwd:        dir,
			ReadOnly:   true,
			AllowShell: &allowFalse,
			Code: `({
				withUndef: git.show({ stat: true }, undefined),
				withNull: git.show({ stat: true }, null),
			})`,
		})
		if resValid.Error != "" {
			t.Fatalf("git.show(opts, undefined/null) failed: %s", resValid.Error)
		}
		m := resValid.Result.(map[string]any)
		for _, k := range []string{"withUndef", "withNull"} {
			if s, _ := m[k].(string); !strings.Contains(s, "INIT_COMMIT") {
				t.Fatalf("%s: expected INIT_COMMIT in output, got %q", k, s)
			}
		}
	})
}

func TestEmptyBatchOptionsAndZipGrepArgPositions(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "sample.go"), "package demo\nfunc Alpha() {}\n")
	zf, err := os.Create(filepath.Join(dir, "bundle.zip"))
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	w, err := zw.Create("a.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("hello zip\n"))
	_ = zw.Close()
	_ = zf.Close()

	allowShell := true
	cases := []struct {
		name string
		code string
		want string
	}{
		{"sh.parallel empty unknown opt", `sh.parallel([], { bogus: 1 })`, `"bogus"`},
		{"sh.parallel empty non-object opt", `sh.parallel([], "bad")`, "second argument must be an options object"},
		{"sh.checkAll empty unknown opt", `sh.checkAll([], { bogus: 1 })`, `"bogus"`},
		{"sh.checkAll empty array opt", `sh.checkAll([], [])`, "not an array"},
		{"zip.grep invalid arg3 bool", `zip.grep("bundle.zip", "hello", true)`, "third argument must be a glob string, options object, or positive integer"},
		{"zip.grep invalid arg3 array", `zip.grep("bundle.zip", "hello", ["*.txt"])`, "third argument must be a glob string, options object, or positive integer, not an array"},
		{"zip.grep invalid arg4 string", `zip.grep("bundle.zip", "hello", "*.txt", "bad")`, "fourth argument must be an options object or positive integer"},
		{"fs.grep invalid arg2 bool", `fs.grep("Alpha", true)`, "second argument must be a glob string, options object, or positive integer"},
		{"fs.grep invalid arg3 string", `fs.grep("Alpha", "*.go", "bad")`, "third argument must be an options object or positive integer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := runCodeExec(ExecRequest{Cwd: dir, AllowShell: &allowShell, Code: tc.code})
			if r.Error == "" || !strings.Contains(r.Error, "TypeError") || !strings.Contains(r.Error, tc.want) {
				t.Fatalf("%s: expected TypeError containing %q, got %q", tc.name, tc.want, r.Error)
			}
		})
	}

	// Valid empty shell batch calls remain side-effect free and do not consume quota.
	rValid := runCodeExec(ExecRequest{
		Cwd:        dir,
		AllowShell: &allowShell,
		Code: `({
			p: sh.parallel([], { tail: 5 }),
			pUndef: sh.parallel([], undefined),
			c: sh.checkAll([], null),
			ok: sh.run("echo STILL_OK").stdout.trim()
		})`,
	})
	if rValid.Error != "" {
		t.Fatalf("valid empty batch shell calls failed: %s", rValid.Error)
	}
	m := rValid.Result.(map[string]any)
	if m["ok"] != "STILL_OK" {
		t.Fatalf("expected STILL_OK, got %+v", m)
	}
}
