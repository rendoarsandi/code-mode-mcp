package main

import (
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
