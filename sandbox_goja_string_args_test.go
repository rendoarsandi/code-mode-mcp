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
			var r = sh.run("echo quota_ok", { print: false });
			var t = sh.$`+"`echo ${'tmpl_ok'}`"+`;
			var c = sh.run({ toString() { return "echo coerced_ok"; } }, { print: false });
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

func TestRejectUnsafeCoercionsShellBindings(t *testing.T) {
	ws := t.TempDir()
	allowShell := true

	cases := []struct {
		name       string
		callExpr   string
		wantSubstr string
	}{
		{name: "sh.run array", callExpr: `sh.run(["echo", "hi"])`, wantSubstr: "single shell command string"},
		{name: "sh.check array", callExpr: `sh.check(["echo", "hi"])`, wantSubstr: "single shell command string"},
		{name: "sh.spawn array", callExpr: `sh.spawn(["echo", "hi"])`, wantSubstr: "single shell command string"},
		{name: "sh.run plain object", callExpr: `sh.run({ cmd: "echo hi" })`, wantSubstr: "must be a string, not an object"},
		{name: "sh.check plain object", callExpr: `sh.check({ cmd: "echo hi" })`, wantSubstr: "must be a string, not an object"},
		{name: "sh.spawn plain object", callExpr: `sh.spawn({ cmd: "echo hi" })`, wantSubstr: "must be a string, not an object"},
		{name: "sh.$ plain object", callExpr: `sh.$({ cmd: "echo hi" })`, wantSubstr: "must be a string, not an object"},
		{name: "sh.$ plain args array", callExpr: `sh.$(["echo", "hello"])`, wantSubstr: "single shell command string"},
		{name: "global $ plain args array", callExpr: `$(["go", "test", "./..."])`, wantSubstr: "single shell command string"},
		{name: "sh.$ array with inherited Array.prototype.raw", callExpr: `(function() { Array.prototype.raw = []; try { return sh.$(["echo", "hello"]); } finally { delete Array.prototype.raw; } })()`, wantSubstr: "single shell command string"},
		{name: "sh.$ array with non-array raw", callExpr: `(function() { var a = ["echo", "hello"]; a.raw = "echo"; return sh.$(a); })()`, wantSubstr: "single shell command string"},
		{name: "sh.$ synthetic template with object part", callExpr: `(function() { var a = [{ cmd: "echo" }]; a.raw = []; return sh.$(a); })()`, wantSubstr: "template part must be a string, not an object"},
		{name: "sh.$ synthetic template with array part", callExpr: `(function() { var a = [["echo"]]; a.raw = []; return sh.$(a); })()`, wantSubstr: "template part must be a string, not an array"},
		{name: "sh.$ template interpolated plain object", callExpr: "sh.$`echo ${{ a: 1 }}`", wantSubstr: "must be a string, not an object"},
		{name: "sh.$ template interpolated raw object", callExpr: "sh.$`echo ${{ raw: { a: 1 } }}`", wantSubstr: "raw must be a string, not an object"},
		{name: "sh.$ template interpolated function", callExpr: "sh.$`echo ${function() {}}`", wantSubstr: "must be a string, not a function"},
		{name: "sh.$ template interpolated regexp", callExpr: "sh.$`echo ${/abc/}`", wantSubstr: "must be a string, not a RegExp"},
		{name: "sh.run null-proto object", callExpr: `sh.run(Object.create(null))`, wantSubstr: "must be a string, not an object"},
		{name: "sh.run non-callable toString", callExpr: `sh.run({ toString: 123 })`, wantSubstr: "must be a string, not an object"},
		{name: "sh.run function", callExpr: `sh.run(function() { return "echo hi"; })`, wantSubstr: "must be a string, not a function"},
		{name: "sh.run regexp", callExpr: `sh.run(/echo hi/)`, wantSubstr: "must be a string, not a RegExp"},
		{name: "sh.tmpFile array name", callExpr: `sh.tmpFile(["a.txt"], "hi")`, wantSubstr: "must be a string, not an array"},
		{name: "sh.tmpFile object content", callExpr: `sh.tmpFile("a.txt", { port: 8080 })`, wantSubstr: "JSON.stringify(...)"},
		{name: "sh.tmpFile array content", callExpr: `sh.tmpFile("a.txt", ["lineA", "lineB"])`, wantSubstr: `.join("\n")`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stagedName := "staged_unsafe_" + strings.ReplaceAll(tc.name, " ", "_") + ".txt"
			code := fmt.Sprintf(`
				fs.write(%q, "pending");
				var caught = null;
				try {
					%s;
				} catch (e) {
					caught = e.name + ": " + e.message;
				}
				var rev = fs.revert();
				({ caught: caught, reverted: rev.reverted });
			`, stagedName, tc.callExpr)
			res := runCodeExec(ExecRequest{
				Cwd:        ws,
				AllowShell: &allowShell,
				Code:       code,
			})
			if res.Error != "" {
				t.Fatalf("%s: unexpected script error: %s", tc.name, res.Error)
			}
			m, ok := res.Result.(map[string]any)
			if !ok {
				t.Fatalf("%s: expected map result, got %#v", tc.name, res.Result)
			}
			caught := fmt.Sprint(m["caught"])
			if !strings.Contains(caught, "TypeError") || !strings.Contains(caught, tc.wantSubstr) {
				t.Fatalf("%s: expected TypeError containing %q, got %q", tc.name, tc.wantSubstr, caught)
			}
			if m["reverted"] != int64(1) {
				t.Fatalf("%s: expected staged write to remain uncommitted and be reverted, got %#v", tc.name, m)
			}
			if _, err := os.Stat(filepath.Join(ws, stagedName)); err == nil {
				t.Fatalf("%s: staged file %q was unexpectedly committed to disk", tc.name, stagedName)
			}
		})
	}

	t.Run("zero shell quota spent on array and object commands", func(t *testing.T) {
		code := fmt.Sprintf(`
			var errs = 0;
			for (var i = 0; i < %d; i++) {
				for (var fn of [
					function() { sh.run(["echo", "hi"]); },
					function() { sh.check(["echo", "hi"]); },
					function() { sh.spawn(["echo", "hi"]); },
					function() { sh.$(["echo", "hello"]); },
					function() { $(["go", "test", "./..."]); },
					function() { sh.$`+"`echo ${{ a: 1 }}`"+`; },
					function() { sh.run({ cmd: "echo hi" }); },
					function() { sh.check(Object.create(null)); },
					function() { sh.spawn(function() {}); }
				]) {
					try { fn(); } catch (e) { if (e.name === "TypeError") errs++; }
				}
			}
			var r = sh.run("echo unsafe_quota_ok", { print: false });
			var t = sh.$`+"`echo ${'tmpl_quota_ok'}`"+`;
			JSON.stringify({ errs: errs, run: r.stdout.trim(), tmpl: t.stdout.trim() });
		`, maxShellCallsPerExec+2)
		res := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowShell,
			Code:       code,
		})
		if res.Error != "" {
			t.Fatalf("expected valid shell call after unsafe rejections to succeed, got error: %s", res.Error)
		}
		wantErrs := (maxShellCallsPerExec + 2) * 9
		out := fmt.Sprint(res.Result)
		if !strings.Contains(out, fmt.Sprintf(`"errs":%d`, wantErrs)) {
			t.Fatalf("expected %d TypeErrors, got %s", wantErrs, out)
		}
		if !strings.Contains(out, `"run":"unsafe_quota_ok"`) || !strings.Contains(out, `"tmpl":"tmpl_quota_ok"`) {
			t.Fatalf("unexpected shell output: %s", out)
		}
	})
}

func TestSHQuoteValidation(t *testing.T) {
	ws := t.TempDir()
	allowShell := true

	rejectCases := []struct {
		name       string
		code       string
		wantSubstr string
	}{
		{name: "plain object", code: `sh.quote({ a: 1 })`, wantSubstr: "sh.quote(value): value must be a string, not an object"},
		{name: "null-proto object", code: `sh.quote(Object.create(null))`, wantSubstr: "sh.quote(value): value must be a string, not an object"},
		{name: "non-callable toString", code: `sh.quote({ toString: 123 })`, wantSubstr: "sh.quote(value): value must be a string, not an object"},
		{name: "function", code: `sh.quote(function() { return "hi"; })`, wantSubstr: "sh.quote(value): value must be a string, not a function"},
		{name: "function with raw prop", code: `var f = function() {}; f.raw = "rm -rf /"; sh.quote(f);`, wantSubstr: "sh.quote(value): value must be a string, not a function"},
		{name: "regexp", code: `sh.quote(/abc/)`, wantSubstr: "sh.quote(value): value must be a string, not a RegExp"},
		{name: "regexp with raw prop", code: `var r = /abc/; r.raw = "rm -rf /"; sh.quote(r);`, wantSubstr: "sh.quote(value): value must be a string, not a RegExp"},
		{name: "raw plain object", code: `sh.quote({ raw: { a: 1 } })`, wantSubstr: "sh.quote(value): raw must be a string, not an object"},
		{name: "raw array", code: `sh.quote({ raw: ["a", "b"] })`, wantSubstr: "sh.quote(value): raw must be a string, not an array"},
		{name: "raw function", code: `sh.quote({ raw: function() {} })`, wantSubstr: "sh.quote(value): raw must be a string, not a function"},
		{name: "raw regexp", code: `sh.quote({ raw: /abc/ })`, wantSubstr: "sh.quote(value): raw must be a string, not a RegExp"},
		{name: "raw null falls through to plain object rejection", code: `sh.quote({ raw: null })`, wantSubstr: "sh.quote(value): value must be a string, not an object"},
		{name: "raw undefined falls through to plain object rejection", code: `sh.quote({ raw: undefined })`, wantSubstr: "sh.quote(value): value must be a string, not an object"},
		{name: "array containing plain object", code: `sh.quote(["ok", { bad: 1 }])`, wantSubstr: "sh.quote(value): value must be a string, not an object"},
		{name: "array containing invalid raw wrapper", code: `sh.quote(["ok", { raw: /bad/ }])`, wantSubstr: "sh.quote(value): raw must be a string, not a RegExp"},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			res := execNoShell(ws, tc.code)
			assertTypeErrorResult(t, tc.name, res, tc.wantSubstr)
		})
	}

	t.Run("valid sh.quote and sh.$ behaviors preserved", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:        ws,
			AllowShell: &allowShell,
			Code: `
				var custom = { toString() { return "a'b"; } };
				var customRaw = { raw: { toString() { return "--flag=1"; } } };
				var nullProtoRaw = Object.assign(Object.create(null), { raw: "--null-proto" });
				var tmpl = sh.$` + "`printf '%s|%s|%s' ${\"hello world\"} ${{ raw: \"raw_ok\" }} ${custom}`" + `;
				var strCmd = sh.$("printf 'str_ok'");
				var validArr = ["x y", 42, true, null, undefined, { raw: "--raw" }, custom];
				({
					empty: sh.quote(),
					undef: sh.quote(undefined),
					nul: sh.quote(null),
					num: sh.quote(42),
					bool: sh.quote(false),
					str: sh.quote("a b'c"),
					custom: sh.quote(custom),
					rawStr: sh.quote({ raw: "--verbose" }),
					customRaw: sh.quote(customRaw),
					nullProtoRaw: sh.quote(nullProtoRaw),
					arr: sh.quote(validArr),
					tmpl: tmpl.stdout,
					strCmd: strCmd.stdout,
				});
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		m, ok := res.Result.(map[string]any)
		if !ok {
			t.Fatalf("expected map result, got %#v", res.Result)
		}
		want := map[string]string{
			"empty":        "''",
			"undef":        "''",
			"nul":          "''",
			"num":          "'42'",
			"bool":         "'false'",
			"str":          "'a b'\\''c'",
			"custom":       "'a'\\''b'",
			"rawStr":       "--verbose",
			"customRaw":    "--flag=1",
			"nullProtoRaw": "--null-proto",
			"arr":          "'x y' '42' 'true' '' '' --raw 'a'\\''b'",
			"tmpl":         "hello world|raw_ok|a'b",
			"strCmd":       "str_ok",
		}
		for k, w := range want {
			if got := fmt.Sprint(m[k]); got != w {
				t.Fatalf("%s = %q, want %q", k, got, w)
			}
		}
	})
}

func TestRejectUnsafeCoercionsFSWriteAndEditBindings(t *testing.T) {
	ws := t.TempDir()
	orig := "line1\nold\nline3\n"
	mustWriteFile(t, filepath.Join(ws, "a.go"), orig)

	cases := []struct {
		name       string
		code       string
		wantSubstr string
	}{
		{name: "fs.write object content", code: `fs.write("cfg.json", { port: 8080 })`, wantSubstr: "JSON.stringify(...)"},
		{name: "fs.write array content", code: `fs.write("cfg.json", ["lineA", "lineB"])`, wantSubstr: `.join("\n")`},
		{name: "fs.write null-proto content", code: `fs.write("cfg.json", Object.create(null))`, wantSubstr: "JSON.stringify(...)"},
		{name: "fs.write function content", code: `fs.write("cfg.json", function() {})`, wantSubstr: "must be a string, not a function"},
		{name: "fs.write regexp content", code: `fs.write("cfg.json", /abc/)`, wantSubstr: "must be a string, not a RegExp"},
		{name: "fs.write array path", code: `fs.write(["cfg.json"], "ok")`, wantSubstr: "must be a string, not an array"},
		{name: "fs.write object path", code: `fs.write({ path: "cfg.json" }, "ok")`, wantSubstr: "must be a string, not an object"},
		{name: "fs.append object content", code: `fs.append("a.go", { port: 8080 })`, wantSubstr: "JSON.stringify(...)"},
		{name: "fs.append array content", code: `fs.append("a.go", ["lineA", "lineB"])`, wantSubstr: `.join("\n")`},

		{name: "fs.edit object replacement", code: `fs.edit("a.go", "old", { port: 8080 })`, wantSubstr: "JSON.stringify(...)"},
		{name: "fs.edit array replacement", code: `fs.edit("a.go", "old", ["lineA", "lineB"])`, wantSubstr: `.join("\n")`},
		{name: "fs.edit null-proto replacement", code: `fs.edit("a.go", "old", Object.create(null))`, wantSubstr: "JSON.stringify(...)"},
		{name: "fs.edit function replacement", code: `fs.edit("a.go", "old", function() {})`, wantSubstr: "must be a string, not a function"},
		{name: "fs.edit regexp replacement", code: `fs.edit("a.go", "old", /new/)`, wantSubstr: "must be a string, not a RegExp"},
		{name: "fs.edit regexp target keeps hint", code: `fs.edit("a.go", /old/, "new")`, wantSubstr: fsEditRegExpHint},
		{name: "fs.edit function target", code: `fs.edit("a.go", function() {}, "new")`, wantSubstr: "must be a string, not a function"},
		{name: "fs.edit spec object replacement", code: `fs.edit("a.go", { target: "old", replacement: { port: 8080 } })`, wantSubstr: "JSON.stringify(...)"},
		{name: "fs.edit spec array replacement", code: `fs.edit("a.go", { target: "old", replacement: ["lineA", "lineB"] })`, wantSubstr: `.join("\n")`},
		{name: "fs.edit spec array target", code: `fs.edit("a.go", { target: ["old"], replacement: "new" })`, wantSubstr: "must be a string, not an array"},
		{name: "fs.edit spec object target", code: `fs.edit("a.go", { target: { a: 1 }, replacement: "new" })`, wantSubstr: "must be a string, not an object"},
		{name: "fs.edit spec regexp target keeps hint", code: `fs.edit("a.go", { target: /old/, replacement: "new" })`, wantSubstr: fsEditRegExpHint},
		{name: "fs.edit multi-edit array replacement", code: `fs.edit("a.go", [{ target: "old", replacement: ["lineA", "lineB"] }])`, wantSubstr: `.join("\n")`},
		{name: "fs.replaceAll object replacement", code: `fs.replaceAll("a.go", "old", { port: 8080 })`, wantSubstr: "JSON.stringify(...)"},
		{name: "fs.replaceAll spec array replacement", code: `fs.replaceAll("a.go", { target: "old", replacement: ["lineA", "lineB"] })`, wantSubstr: `.join("\n")`},

		{name: "fs.editLines array replacement", code: `fs.editLines("a.go", 1, 2, ["lineA", "lineB"])`, wantSubstr: `.join("\n")`},
		{name: "fs.editLines object replacement", code: `fs.editLines("a.go", 1, 2, { port: 8080 })`, wantSubstr: "JSON.stringify(...)"},
		{name: "fs.editLines null-proto replacement", code: `fs.editLines("a.go", 1, 2, Object.create(null))`, wantSubstr: "JSON.stringify(...)"},
		{name: "fs.editLines function replacement", code: `fs.editLines("a.go", 1, 2, function() {})`, wantSubstr: "must be a string, not a function"},
		{name: "fs.editLines regexp replacement", code: `fs.editLines("a.go", 1, 2, /x/)`, wantSubstr: "must be a string, not a RegExp"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := execNoShell(ws, tc.code)
			assertTypeErrorResult(t, tc.name, res, tc.wantSubstr)
			if len(res.EditedFiles) != 0 {
				t.Fatalf("%s: expected zero files changed, got %v", tc.name, res.EditedFiles)
			}
			if _, err := os.Stat(filepath.Join(ws, "cfg.json")); err == nil {
				t.Fatalf("%s: unexpected cfg.json created on disk", tc.name)
			}
			if got := string(mustReadFile(t, filepath.Join(ws, "a.go"))); got != orig {
				t.Fatalf("%s: a.go was modified: %q", tc.name, got)
			}
		})
	}

	t.Run("rejected plain object has no side effects and valid coercions still work", func(t *testing.T) {
		res := execNoShell(ws, `
			var valueOfCalls = 0;
			var plain = { port: 8080, valueOf() { valueOfCalls++; return "side_effect"; } };
			var threw = false;
			try {
				fs.write("never.json", plain);
			} catch (e) {
				threw = e.name === "TypeError";
			}
			var nullProtoWithToString = Object.assign(Object.create(null), { toString() { return "nullproto.txt"; } });
			fs.write(nullProtoWithToString, true);
			fs.edit("a.go", { target: "old", replacement: { toString() { return "updated"; } } });
			fs.edit("a.go", [{ target: "line3", replacement: 99 }]);
			JSON.stringify({ threw: threw, valueOfCalls: valueOfCalls, keys: Object.keys(plain).sort() });
		`)
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		out := fmt.Sprint(res.Result)
		if !strings.Contains(out, `"threw":true`) || !strings.Contains(out, `"valueOfCalls":0`) {
			t.Fatalf("expected TypeError without invoking valueOf(), got %s", out)
		}
		if got := string(mustReadFile(t, filepath.Join(ws, "nullproto.txt"))); got != "true" {
			t.Fatalf("nullproto.txt = %q, want %q", got, "true")
		}
		if got := string(mustReadFile(t, filepath.Join(ws, "a.go"))); got != "line1\nupdated\n99\n" {
			t.Fatalf("a.go = %q, want %q", got, "line1\nupdated\n99\n")
		}
	})
}

func TestRejectUnsafeCoercionsFSReadZipAndNetBindings(t *testing.T) {
	ws := t.TempDir()
	mustWriteFile(t, filepath.Join(ws, "a.go"), "package a\nfunc Hello() {}\n")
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
		{name: "fs.read array", code: `fs.read(["a.go", "b.go"])`, wantSubstr: "must be a string, not an array"},
		{name: "fs.read plain object", code: `fs.read({ path: "a.go" })`, wantSubstr: "must be a string, not an object"},
		{name: "fs.read null-proto", code: `fs.read(Object.create(null))`, wantSubstr: "must be a string, not an object"},
		{name: "fs.read function", code: `fs.read(function() {})`, wantSubstr: "must be a string, not a function"},
		{name: "fs.read regexp", code: `fs.read(/a\.go/)`, wantSubstr: "must be a string, not a RegExp"},
		{name: "fs.readLines array", code: `fs.readLines(["a.go"])`, wantSubstr: "must be a string, not an array"},
		{name: "fs.stat array", code: `fs.stat(["a.go"])`, wantSubstr: "must be a string, not an array"},
		{name: "fs.exists array", code: `fs.exists(["a.go"])`, wantSubstr: "must be a string, not an array"},
		{name: "fs.json array", code: `fs.json(["a.go"])`, wantSubstr: "must be a string, not an array"},
		{name: "fs.symbols array", code: `fs.symbols(["a.go"])`, wantSubstr: "must be a string, not an array"},
		{name: "fs.readFn array path", code: `fs.readFn(["a.go"], "Hello")`, wantSubstr: "must be a string, not an array"},
		{name: "fs.readFnAt array path", code: `fs.readFnAt(["a.go"], 1)`, wantSubstr: "must be a string, not an array"},
		{name: "fs.findSymbol array", code: `fs.findSymbol(["Hello"])`, wantSubstr: "must be a string, not an array"},
		{name: "fs.callers array", code: `fs.callers(["Hello"])`, wantSubstr: "must be a string, not an array"},
		{name: "zip.read array path", code: `zip.read(["arc.zip"], "hello.txt")`, wantSubstr: "must be a string, not an array"},
		{name: "zip.read array entry", code: `zip.read("arc.zip", ["hello.txt"])`, wantSubstr: "must be a string, not an array"},
		{name: "zip.list array path", code: `zip.list(["arc.zip"])`, wantSubstr: "must be a string, not an array"},
		{name: "zip.grep array path", code: `zip.grep(["arc.zip"], "hello")`, wantSubstr: "must be a string, not an array"},
		{name: "net.fetch array url", code: `net.fetch(["https://example.com"])`, wantSubstr: "must be a string, not an array"},
		{name: "net.fetch object url", code: `net.fetch({ url: "https://example.com" })`, wantSubstr: "must be a string, not an object"},
		{name: "net.fetch null-proto url", code: `net.fetch(Object.create(null))`, wantSubstr: "must be a string, not an object"},
		{name: "net.fetch function url", code: `net.fetch(function() {})`, wantSubstr: "must be a string, not a function"},
		{name: "net.fetch regexp url", code: `net.fetch(/example/)`, wantSubstr: "must be a string, not a RegExp"},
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
}

func TestParseFSEditSpecsNonPlainObjectTargetErrors(t *testing.T) {
	ws := t.TempDir()
	mustWriteFile(t, filepath.Join(ws, "a.go"), "package a\nfunc Hello() {}\n")

	cases := []struct {
		name string
		code string
		want string
	}{
		{"fs.edit Uint8Array target 3-arg", `fs.edit("a.go", new Uint8Array(4), "x")`, "target must be a string, not a TypedArray"},
		{"fs.edit ArrayBuffer target 3-arg", `fs.edit("a.go", new ArrayBuffer(8), "x")`, "target must be a string, not an ArrayBuffer"},
		{"fs.edit Proxy target 3-arg", `fs.edit("a.go", new Proxy({}, {}), "x")`, "target must be a string, not a Proxy"},
		{"fs.edit DataView target 3-arg", `fs.edit("a.go", new DataView(new ArrayBuffer(8)), "x")`, "target must be a string, not an object"},
		{"fs.edit Map target 3-arg", `fs.edit("a.go", new Map(), "x")`, "target must be a string, not an object"},
		{"fs.edit Proxy target 2-arg", `fs.edit("a.go", new Proxy({}, {}))`, "expected fs.edit("},
		{"fs.replaceAll Uint8Array target 3-arg", `fs.replaceAll(["a.go"], new Uint8Array(4), "x")`, "target must be a string, not a TypedArray"},
		{"fs.replaceAll Proxy target 3-arg", `fs.replaceAll(["a.go"], new Proxy({}, {}), "x")`, "target must be a string, not a Proxy"},
		{"fs.replaceAll DataView target 3-arg", `fs.replaceAll(["a.go"], new DataView(new ArrayBuffer(8)), "x")`, "target must be a string, not an object"},
		{"fs.replaceAll Map target 3-arg", `fs.replaceAll(["a.go"], new Map(), "x")`, "target must be a string, not an object"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := execNoShell(ws, tc.code)
			if res.Error == "" || !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.want) || strings.Contains(res.Error, "opts must be a plain object") {
				t.Fatalf("%s: expected TypeError containing %q (not blaming opts), got %q", tc.name, tc.want, res.Error)
			}
		})
	}
}
