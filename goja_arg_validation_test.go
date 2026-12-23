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
