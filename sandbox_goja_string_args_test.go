package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func assertTypeErrorResult(t *testing.T, label string, res ExecResult, wantSubstr string) {
	t.Helper()
	if res.Error == "" {
		t.Fatalf("%s: expected TypeError, got success (result=%#v)", label, res.Result)
	}
	if !strings.Contains(res.Error, "TypeError") {
		t.Fatalf("%s: expected TypeError, got %q", label, res.Error)
	}
	if wantSubstr != "" && !strings.Contains(res.Error, wantSubstr) {
		t.Fatalf("%s: expected error containing %q, got %q", label, wantSubstr, res.Error)
	}
}

func TestRejectNullUndefinedFSWriteBindings(t *testing.T) {
	ws := t.TempDir()
	mustWriteFile(t, filepath.Join(ws, "target.txt"), "line1\nline2\nline3\n")

	cases := []struct {
		name       string
		code       string
		wantSubstr string
	}{
		{name: "fs.write undefined path", code: `fs.write(undefined, "hello")`, wantSubstr: "fs.write(path, content) requires path"},
		{name: "fs.write null path", code: `fs.write(null, "hello")`, wantSubstr: "fs.write(path, content) requires path"},
		{name: "fs.write blank path", code: `fs.write("   ", "hello")`, wantSubstr: "path cannot be empty"},
		{name: "fs.write undefined content", code: `fs.write("new.txt", undefined)`, wantSubstr: "fs.write(path, content) requires content"},
		{name: "fs.write null content", code: `fs.write("new.txt", null)`, wantSubstr: "fs.write(path, content) requires content"},

		{name: "fs.edit undefined path", code: `fs.edit(undefined, "line1", "changed")`, wantSubstr: "fs.edit(path, target, replacement, opts?) requires path"},
		{name: "fs.edit null path", code: `fs.edit(null, "line1", "changed")`, wantSubstr: "fs.edit(path, target, replacement, opts?) requires path"},
		{name: "fs.edit undefined target", code: `fs.edit("target.txt", undefined, "changed")`, wantSubstr: "requires target and replacement"},
		{name: "fs.edit null target", code: `fs.edit("target.txt", null, "changed")`, wantSubstr: "requires target and replacement"},
		{name: "fs.edit undefined replacement", code: `fs.edit("target.txt", "line1", undefined)`, wantSubstr: "requires target and replacement"},
		{name: "fs.edit null replacement", code: `fs.edit("target.txt", "line1", null)`, wantSubstr: "requires target and replacement"},

		{name: "fs.editLines undefined path", code: `fs.editLines(undefined, 1, 1, "changed")`, wantSubstr: "fs.editLines(path, startLine, endLine, replacement, opts?) requires path"},
		{name: "fs.editLines null path", code: `fs.editLines(null, 1, 1, "changed")`, wantSubstr: "fs.editLines(path, startLine, endLine, replacement, opts?) requires path"},
		{name: "fs.editLines undefined replacement", code: `fs.editLines("target.txt", 1, 1, undefined)`, wantSubstr: "fs.editLines(path, startLine, endLine, replacement, opts?) requires replacement"},
		{name: "fs.editLines null replacement", code: `fs.editLines("target.txt", 1, 1, null)`, wantSubstr: "fs.editLines(path, startLine, endLine, replacement, opts?) requires replacement"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := execNoShell(ws, tc.code)
			assertTypeErrorResult(t, tc.name, res, tc.wantSubstr)
			if len(res.EditedFiles) != 0 {
				t.Fatalf("%s: expected zero files changed, got %v", tc.name, res.EditedFiles)
			}
			for _, forbidden := range []string{"undefined", "null", "new.txt"} {
				if _, err := os.Stat(filepath.Join(ws, forbidden)); err == nil {
					t.Fatalf("%s: unexpected file %q created on disk", tc.name, forbidden)
				}
			}
			if got := string(mustReadFile(t, filepath.Join(ws, "target.txt"))); got != "line1\nline2\nline3\n" {
				t.Fatalf("%s: target.txt was modified: %q", tc.name, got)
			}
		})
	}

	// Empty string content/replacement and non-nullish JS coercion must still work.
	t.Run("non-nullish coercion and empty content", func(t *testing.T) {
		res := execNoShell(ws, `
			fs.write({ toString() { return "coerced.txt"; } }, 42);
			fs.write("empty.txt", "");
			fs.edit("target.txt", "line2\n", "");
			fs.editLines("target.txt", 2, 2, "");
			"ok";
		`)
		if res.Error != "" {
			t.Fatalf("expected valid writes/edits to succeed, got error: %s", res.Error)
		}
		if got := string(mustReadFile(t, filepath.Join(ws, "coerced.txt"))); got != "42" {
			t.Fatalf("coerced.txt = %q, want %q", got, "42")
		}
		if got := string(mustReadFile(t, filepath.Join(ws, "empty.txt"))); got != "" {
			t.Fatalf("empty.txt = %q, want empty", got)
		}
		if got := string(mustReadFile(t, filepath.Join(ws, "target.txt"))); got != "line1\n" {
			t.Fatalf("target.txt = %q, want %q", got, "line1\n")
		}
	})
}

func TestRejectNullUndefinedShellBindings(t *testing.T) {
	ws := t.TempDir()
	allowShell := true

	cases := []struct {
		name       string
		callExpr   string
		wantSubstr string
	}{
		{name: "sh.run undefined", callExpr: `sh.run(undefined)`, wantSubstr: "sh.run(command, opts?) requires command"},
		{name: "sh.run null", callExpr: `sh.run(null)`, wantSubstr: "sh.run(command, opts?) requires command"},
		{name: "sh.spawn undefined", callExpr: `sh.spawn(undefined)`, wantSubstr: "sh.spawn(command, opts?) requires command"},
		{name: "sh.spawn null", callExpr: `sh.spawn(null)`, wantSubstr: "sh.spawn(command, opts?) requires command"},
		{name: "sh.check undefined", callExpr: `sh.check(undefined)`, wantSubstr: "sh.check(command, optsOrFilterRegex?) requires command"},
		{name: "sh.check null", callExpr: `sh.check(null)`, wantSubstr: "sh.check(command, optsOrFilterRegex?) requires command"},
		{name: "sh.$ undefined", callExpr: `sh.$(undefined)`, wantSubstr: "requires command"},
		{name: "sh.$ null", callExpr: `sh.$(null)`, wantSubstr: "requires command"},
		{name: "sh.tmpFile undefined name", callExpr: `sh.tmpFile(undefined, "x")`, wantSubstr: "sh.tmpFile(name, content) requires name"},
		{name: "sh.tmpFile null name", callExpr: `sh.tmpFile(null, "x")`, wantSubstr: "sh.tmpFile(name, content) requires name"},
		{name: "sh.tmpFile undefined content", callExpr: `sh.tmpFile("a.txt", undefined)`, wantSubstr: "sh.tmpFile(name, content) requires content"},
		{name: "sh.tmpFile null content", callExpr: `sh.tmpFile("a.txt", null)`, wantSubstr: "sh.tmpFile(name, content) requires content"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stagedName := "staged_" + strings.ReplaceAll(tc.name, " ", "_") + ".txt"
			// Stage a write, invoke the invalid shell binding, catch the TypeError, and verify
			// the staged write was NOT committed (so fs.revert() reverts it cleanly and it never hits disk).
			code := fmt.Sprintf(`
				fs.write(%q, "pending");
				var caught = null;
				try {
					%s;
				} catch (e) {
					caught = e.name + ": " + e.message;
				}
				var rev = fs.revert();
				JSON.stringify({ caught: caught, reverted: rev.reverted });
			`, stagedName, tc.callExpr)
			res := runCodeExec(ExecRequest{
				Cwd:        ws,
				AllowShell: &allowShell,
				Code:       code,
			})
			if res.Error != "" {
				t.Fatalf("%s: unexpected script error: %s", tc.name, res.Error)
			}
			out := fmt.Sprint(res.Result)
			if !strings.Contains(out, "TypeError") || !strings.Contains(out, tc.wantSubstr) {
				t.Fatalf("%s: expected TypeError containing %q, got %s", tc.name, tc.wantSubstr, out)
			}
			if !strings.Contains(out, `"reverted":1`) {
				t.Fatalf("%s: expected staged write to remain uncommitted and be reverted, got %s", tc.name, out)
			}
			if _, err := os.Stat(filepath.Join(ws, stagedName)); err == nil {
				t.Fatalf("%s: staged file %q was unexpectedly committed to disk", tc.name, stagedName)
			}
		})
	}

	// Calling invalid shell bindings more than maxShellCallsPerExec times must spend zero shell quota.
	t.Run("zero shell quota spent on nullish commands", func(t *testing.T) {
		code := fmt.Sprintf(`
			var errs = 0;
			for (var i = 0; i < %d; i++) {
				for (var fn of [
					function() { sh.run(undefined); },
					function() { sh.run(null); },
					function() { sh.spawn(undefined); },
					function() { sh.spawn(null); },
					function() { sh.check(undefined); },
					function() { sh.check(null); },
					function() { sh.$(undefined); },
					function() { sh.$(null); }
				]) {
					try { fn(); } catch (e) { if (e.name === "TypeError") errs++; }
				}
			}
			var r = sh.run("echo quota_ok", { autoPrint: false });
			var t = sh.$`+"`echo ${'tmpl_ok'}`"+`;
			var c = sh.run({ toString() { return "echo coerced_ok"; } }, { autoPrint: false });
			JSON.stringify({ errs: errs, run: r.stdout.trim(), tmpl: t.stdout.trim(), coerced: c.stdout.trim() });
		`, maxShellCallsPerExec+2)
		res := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowShell,
			Code:       code,
		})
		if res.Error != "" {
			t.Fatalf("expected valid shell calls after nullish rejections to succeed, got error: %s", res.Error)
		}
		wantErrs := (maxShellCallsPerExec + 2) * 8
		out := fmt.Sprint(res.Result)
		if !strings.Contains(out, fmt.Sprintf(`"errs":%d`, wantErrs)) {
			t.Fatalf("expected %d TypeErrors, got %s", wantErrs, out)
		}
		if !strings.Contains(out, `"run":"quota_ok"`) || !strings.Contains(out, `"tmpl":"tmpl_ok"`) || !strings.Contains(out, `"coerced":"coerced_ok"`) {
			t.Fatalf("unexpected shell outputs: %s", out)
		}
	})
}

func TestRejectNullUndefinedFSReadAndSearchBindings(t *testing.T) {
	ws := t.TempDir()
	mustWriteFile(t, filepath.Join(ws, "sample.go"), "package sample\n\nfunc Hello() string { return \"hi\" }\nfunc Caller() string { return Hello() }\n")
	mustWriteFile(t, filepath.Join(ws, "data.json"), `{"ok":true}`)

	cases := []struct {
		name       string
		code       string
		wantSubstr string
	}{
		{name: "fs.stat undefined", code: `fs.stat(undefined)`, wantSubstr: "fs.stat(path) requires path"},
		{name: "fs.stat null", code: `fs.stat(null)`, wantSubstr: "fs.stat(path) requires path"},
		{name: "fs.json undefined", code: `fs.json(undefined)`, wantSubstr: "fs.json(path) requires path"},
		{name: "fs.json null", code: `fs.json(null)`, wantSubstr: "fs.json(path) requires path"},
		{name: "fs.symbols undefined", code: `fs.symbols(undefined)`, wantSubstr: "fs.symbols(path) requires path"},
		{name: "fs.symbols null", code: `fs.symbols(null)`, wantSubstr: "fs.symbols(path) requires path"},
		{name: "fs.readSmart undefined", code: `fs.readSmart(undefined)`, wantSubstr: "fs.readSmart(pathOrPaths, opts?) requires path or string[]"},
		{name: "fs.readSmart null", code: `fs.readSmart(null)`, wantSubstr: "fs.readSmart(pathOrPaths, opts?) requires path or string[]"},
		{name: "fs.readFn undefined path", code: `fs.readFn(undefined, "Hello")`, wantSubstr: "fs.readFn(path, symbolOrArray, maxLines?) requires path"},
		{name: "fs.readFn null path", code: `fs.readFn(null, "Hello")`, wantSubstr: "fs.readFn(path, symbolOrArray, maxLines?) requires path"},
		{name: "fs.readFn undefined symbol", code: `fs.readFn("sample.go", undefined)`, wantSubstr: "fs.readFn(path, symbolOrArray, maxLines?) requires path and symbol(s)"},
		{name: "fs.readFn null symbol", code: `fs.readFn("sample.go", null)`, wantSubstr: "fs.readFn(path, symbolOrArray, maxLines?) requires path and symbol(s)"},
		{name: "fs.readFnAt undefined path", code: `fs.readFnAt(undefined, 3)`, wantSubstr: "fs.readFnAt(path, line, maxLines?) requires path"},
		{name: "fs.readFnAt null path", code: `fs.readFnAt(null, 3)`, wantSubstr: "fs.readFnAt(path, line, maxLines?) requires path"},
		{name: "fs.read undefined", code: `fs.read(undefined)`, wantSubstr: "fs.read(path, startLine?, endLine?) requires path"},
		{name: "fs.read null", code: `fs.read(null)`, wantSubstr: "fs.read(path, startLine?, endLine?) requires path"},
		{name: "fs.readLines undefined", code: `fs.readLines(undefined)`, wantSubstr: "fs.readLines(path, startLine?, endLine?) requires path"},
		{name: "fs.readLines null", code: `fs.readLines(null)`, wantSubstr: "fs.readLines(path, startLine?, endLine?) requires path"},
		{name: "fs.findSymbol undefined", code: `fs.findSymbol(undefined)`, wantSubstr: "fs.findSymbol(name, globOrOpts?, opts?) requires symbol name"},
		{name: "fs.findSymbol null", code: `fs.findSymbol(null)`, wantSubstr: "fs.findSymbol(name, globOrOpts?, opts?) requires symbol name"},
		{name: "fs.callers undefined", code: `fs.callers(undefined)`, wantSubstr: "fs.callers(symbol, globOrOpts?, opts?) requires symbol name"},
		{name: "fs.callers null", code: `fs.callers(null)`, wantSubstr: "fs.callers(symbol, globOrOpts?, opts?) requires symbol name"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				ReadOnly: true,
				Cwd:      ws,
				Code:     tc.code,
			})
			assertTypeErrorResult(t, tc.name, res, tc.wantSubstr)
		})
	}

	// Optional fs.glob pattern, non-nullish coercion, and path containment errors must be preserved.
	t.Run("optional glob, non-nullish coercion, and containment error preserved", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			ReadOnly: true,
			Cwd:      ws,
			Code: `
				var g1 = fs.glob(undefined);
				var g2 = fs.glob(null);
				var st = fs.stat({ toString() { return "sample.go"; } });
				var txt = fs.read({ toString() { return "data.json"; } });
				JSON.stringify({ g1: g1.length, g2: g2.length, exists: st.exists, txt: txt });
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		out := fmt.Sprint(res.Result)
		if !strings.Contains(out, `"g1":2`) || !strings.Contains(out, `"g2":2`) || !strings.Contains(out, `"exists":true`) {
			t.Fatalf("unexpected output: %s", out)
		}

		escRes := runCodeExec(ExecRequest{
			ReadOnly: true,
			Cwd:      ws,
			Code:     `fs.read("../outside.txt")`,
		})
		if escRes.Error == "" || strings.Contains(escRes.Error, "TypeError") || !strings.Contains(escRes.Error, "escapes workspace root") {
			t.Fatalf("expected workspace escape GoError (not TypeError), got: %q", escRes.Error)
		}
	})
}

func TestRejectNullUndefinedZipAndNetBindings(t *testing.T) {
	ws := t.TempDir()
	zipPath := filepath.Join(ws, "arc.zip")
	writeTestZip(t, zipPath, []zipTestEntry{
		{name: "hello.txt", data: []byte("hello world\n")},
	})

	prevPolicy := setGlobalNetPolicy(&netPolicy{
		Enabled:    true,
		AllowHosts: []string{"example.com"},
	})
	defer setGlobalNetPolicy(prevPolicy)

	cases := []struct {
		name       string
		code       string
		wantSubstr string
	}{
		{name: "zip.list undefined", code: `zip.list(undefined)`, wantSubstr: "zip.list(path, globOrOpts?) requires archive path"},
		{name: "zip.list null", code: `zip.list(null)`, wantSubstr: "zip.list(path, globOrOpts?) requires archive path"},
		{name: "zip.read undefined path", code: `zip.read(undefined, "hello.txt")`, wantSubstr: "zip.read(path, entry, startLineOrOpts?, endLine?) requires archive path"},
		{name: "zip.read null path", code: `zip.read(null, "hello.txt")`, wantSubstr: "zip.read(path, entry, startLineOrOpts?, endLine?) requires archive path"},
		{name: "zip.read undefined entry", code: `zip.read("arc.zip", undefined)`, wantSubstr: "zip.read(path, entry, startLineOrOpts?, endLine?) requires entry name"},
		{name: "zip.read null entry", code: `zip.read("arc.zip", null)`, wantSubstr: "zip.read(path, entry, startLineOrOpts?, endLine?) requires entry name"},
		{name: "zip.grep undefined path", code: `zip.grep(undefined, "hello")`, wantSubstr: "zip.grep(path, pattern, globOrOpts?, optsOrMaxHits?) requires archive path"},
		{name: "zip.grep null path", code: `zip.grep(null, "hello")`, wantSubstr: "zip.grep(path, pattern, globOrOpts?, optsOrMaxHits?) requires archive path"},
		{name: "zip.grep undefined pattern", code: `zip.grep("arc.zip", undefined)`, wantSubstr: "requires a string or RegExp"},
		{name: "zip.grep null pattern", code: `zip.grep("arc.zip", null)`, wantSubstr: "requires a string or RegExp"},
		{name: "net.fetch undefined", code: `net.fetch(undefined)`, wantSubstr: "net.fetch(url, opts?) requires url"},
		{name: "net.fetch null", code: `net.fetch(null)`, wantSubstr: "net.fetch(url, opts?) requires url"},
		{name: "net.fetch blank", code: `net.fetch("   ")`, wantSubstr: "url cannot be empty"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				ReadOnly: true,
				Cwd:      ws,
				Code:     tc.code,
			})
			assertTypeErrorResult(t, tc.name, res, tc.wantSubstr)
		})
	}

	// Non-nullish SSRF / invalid scheme URLs must still fail with GoError (not TypeError).
	t.Run("net.fetch SSRF error type preserved", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			ReadOnly: true,
			Cwd:      ws,
			Code:     `net.fetch("http://127.0.0.1/secret")`,
		})
		if res.Error == "" || strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, "not in allowlist") {
			t.Fatalf("expected SSRF/allowlist GoError (not TypeError), got: %q", res.Error)
		}
	})
}
