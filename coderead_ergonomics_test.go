package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCodeReadErgonomics(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "sub", "deep"), 0755); err != nil {
		t.Fatal(err)
	}
	mustWrite := func(rel, body string) {
		t.Helper()
		full := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.WriteFile(full, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("a.go", "package demo\n\nfunc Alpha() int {\n\treturn Beta()\n}\n\nfunc Beta() int {\n\treturn 42\n}\n")
	mustWrite("sub/b.go", "package sub\n\nfunc Gamma() int {\n\treturn 7\n}\n")
	mustWrite("sub/deep/c.txt", "line1\nline2\nline3\nline4\n")
	mustWrite("notes.md", "Alpha beta GAMMA\n")

	t.Run("grepMany_swapped_args_and_option_aliases", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code: `
				const swapped = fs.grepMany("sub", ["Gamma", "line2"], { maxPerPattern: 1 });
				const swappedDot = fs.grepMany(".", ["Alpha", "Gamma"], { limit: 1, caseInsensitive: true });
				const withDirOpt = fs.grepMany(["Gamma", "Alpha"], { dir: "sub", maxPerPattern: 5 });
				const withItemAliases = fs.grepMany([
					{ pattern: "gamma", dir: "sub", caseInsensitive: true, maxMatches: 1 },
					{ pattern: "line", path: "sub/deep", limit: 2 }
				]);
				return {
					swappedCounts: swapped.map(r => r.count),
					swappedDotCounts: swappedDot.map(r => r.count),
					withDirCounts: withDirOpt.map(r => r.count),
					itemCounts: withItemAliases.map(r => r.count),
				};
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		m := res.Result.(map[string]any)
		for k, want := range map[string]string{
			"swappedCounts":    "[1 1]",
			"swappedDotCounts": "[1 1]",
			"withDirCounts":    "[1 0]",
			"itemCounts":       "[1 2]",
		} {
			if got := fmtSprint(m[k]); got != want {
				t.Errorf("%s = %s, want %s", k, got, want)
			}
		}
	})

	t.Run("search_option_aliases_across_read_apis", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code: `
				return {
					grepLimit: fs.grep("gamma", { dir: "sub", caseInsensitive: true, limit: 1 }).length,
					grepFnLimit: fs.grepFn("return", { path: "a.go", limit: 1 }).length,
					findSymLimit: fs.findSymbol("Alpha", { dir: ".", limit: 1 }).length,
					callersLimit: fs.callers("Beta", { dir: ".", maxResults: 1 }).length,
					globLimit: fs.glob("**/*", { limit: 2 }).length,
					globMax: fs.glob(".", { max: 3 }).length,
					globSubDir: fs.glob("sub"),
					readManyAliases: fs.readMany([
						{ path: "sub/deep/c.txt", start: 2, end: 3 }
					], { numbered: true, maxBytes: 4096 })[0].text,
				};
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		m := res.Result.(map[string]any)
		if m["grepLimit"] != int64(1) || m["grepFnLimit"] != int64(1) || m["findSymLimit"] != int64(1) || m["callersLimit"] != int64(1) {
			t.Fatalf("unexpected search alias counts: %#v", m)
		}
		if m["globLimit"] != int64(2) || m["globMax"] != int64(3) {
			t.Fatalf("unexpected glob alias counts: %#v", m)
		}
		subFiles := toStringSlice(m["globSubDir"])
		wantSub := []string{"sub/b.go", "sub/deep/c.txt"}
		if !slices.Equal(subFiles, wantSub) {
			t.Fatalf("fs.glob('sub') = %v, want %v", subFiles, wantSub)
		}
		if got, _ := m["readManyAliases"].(string); !strings.Contains(got, "2:line2") || !strings.Contains(got, "3:line3") || strings.Contains(got, "line4") {
			t.Fatalf("unexpected readManyAliases: %q", got)
		}
	})

	t.Run("fs_list_shallow_recursive_ignore_and_containment", func(t *testing.T) {
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0644); err != nil {
			t.Fatal(err)
		}
		_ = os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(ws, "escape_link.txt"))
		_ = os.Symlink(outside, filepath.Join(ws, "escape_dir"))

		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code: `
				const root = fs.list(".");
				const rootNoArg = fs.list();
				const sub = fs.list("sub");
				const capped = fs.list(".", { limit: 2 });
				const ignored = fs.list(".", { ignore: ["*.md"] });
				const rec = fs.list("sub", { recursive: true });
				return {
					root,
					rootNoArg,
					sub,
					capped,
					cappedTrunc: capped.truncated,
					ignored,
					rec,
				};
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		m := res.Result.(map[string]any)
		wantRoot := []string{"a.go", "notes.md", "sub/"}
		if got := toStringSlice(m["root"]); !slices.Equal(got, wantRoot) {
			t.Fatalf("fs.list('.') = %v, want %v (symlinks must be excluded)", got, wantRoot)
		}
		if got := toStringSlice(m["rootNoArg"]); !slices.Equal(got, wantRoot) {
			t.Fatalf("fs.list() = %v, want %v", got, wantRoot)
		}
		wantSub := []string{"sub/b.go", "sub/deep/"}
		if got := toStringSlice(m["sub"]); !slices.Equal(got, wantSub) {
			t.Fatalf("fs.list('sub') = %v, want %v", got, wantSub)
		}
		if got := toStringSlice(m["capped"]); len(got) != 2 || m["cappedTrunc"] != true {
			t.Fatalf("fs.list capped = %v (truncated=%v), want len 2 & truncated=true", got, m["cappedTrunc"])
		}
		if got := toStringSlice(m["ignored"]); !slices.Equal(got, []string{"a.go", "sub/"}) {
			t.Fatalf("fs.list ignored = %v", got)
		}
		if got := toStringSlice(m["rec"]); !slices.Equal(got, []string{"sub/b.go", "sub/deep/c.txt"}) {
			t.Fatalf("fs.list recursive = %v", got)
		}

		// Containment: escaping root or traversing symlink dir must fail.
		for _, bad := range []string{`fs.list("..")`, `fs.list("escape_dir")`, `fs.list("a.go")`} {
			r := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: bad})
			if r.Error == "" {
				t.Errorf("%s: expected error, got result %#v", bad, r.Result)
			}
		}
	})

	t.Run("fs_list_sees_staged_files_in_code_exec", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:    ws,
			DryRun: true,
			Code: `
				fs.write("staged.txt", "hi");
				fs.write("newdir/nested.txt", "yo");
				return fs.list(".");
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		got := toStringSlice(res.Result)
		for _, want := range []string{"staged.txt", "newdir/"} {
			if !slices.Contains(got, want) {
				t.Errorf("fs.list('.') in code_exec missing staged entry %q in %v", want, got)
			}
		}
	})

	t.Run("fs_read_and_readLines_object_range", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code: `
				return {
					r1: fs.read("sub/deep/c.txt", { start: 2, end: 3 }),
					r2: fs.readLines("sub/deep/c.txt", { startLine: 2, endLine: 3 }),
					r3: fs.read("sub/deep/c.txt", {}),
				};
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error: %s", res.Error)
		}
		m := res.Result.(map[string]any)
		if m["r1"] != "line2\nline3" {
			t.Errorf("r1 = %q, want %q", m["r1"], "line2\nline3")
		}
		if m["r2"] != "2: line2\n3: line3" {
			t.Errorf("r2 = %q", m["r2"])
		}
		if m["r3"] != "line1\nline2\nline3\nline4\n" {
			t.Errorf("r3 = %q", m["r3"])
		}

		// fs.list and fs.glob support maxDepth/depth pruning (auto-enabling recursive walk on fs.list when maxDepth > 1).
		resDepth := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code: `
				({
					listD1: fs.list(".", { recursive: true, maxDepth: 1 }),
					listD2: fs.list(".", { maxDepth: 2 }),
					listSubD1: fs.list("sub", { recursive: true, depth: 1 }),
					globD2: fs.glob("**/*.txt", { maxDepth: 2 }),
				});
			`,
		})
		if resDepth.Error != "" {
			t.Fatalf("maxDepth error: %s", resDepth.Error)
		}
		dm := resDepth.Result.(map[string]any)
		for _, k := range []string{"listD1", "listD2", "listSubD1", "globD2"} {
			if _, ok := dm[k].([]any); !ok {
				t.Fatalf("expected []any for %s, got %#v", k, dm[k])
			}
		}
		for _, v := range dm["listD2"].([]any) {
			if strings.Contains(v.(string), "sub/deep/c.txt") {
				t.Fatalf("listD2 should prune depth-3 file sub/deep/c.txt, got %#v", dm["listD2"])
			}
		}
		for _, v := range dm["globD2"].([]any) {
			if strings.Contains(v.(string), "sub/deep/c.txt") {
				t.Fatalf("globD2 should prune depth-3 file sub/deep/c.txt, got %#v", dm["globD2"])
			}
		}

		// Unknown key or mixing object with 3rd arg must still throw TypeError.
		for _, bad := range []string{
			`fs.read("sub/deep/c.txt", { bogus: 1 })`,
			`fs.readLines("sub/deep/c.txt", { start: 1 }, 2)`,
		} {
			r := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: bad})
			if r.Error == "" || !strings.Contains(r.Error, "TypeError") {
				t.Errorf("%s: expected TypeError, got err=%q res=%#v", bad, r.Error, r.Result)
			}
		}
	})

	t.Run("findSymbol_and_callers_swapped_args_guard", func(t *testing.T) {
		swappedCases := []struct {
			name       string
			code       string
			wantSubstr string
		}{
			{
				name:       "findSymbol_positional",
				code:       `fs.findSymbol("a.go", "Alpha")`,
				wantSubstr: `fs.findSymbol: globPattern "Alpha" matched 0 files, while first arg "a.go" is an existing path — arguments look swapped; signature is fs.findSymbol(name, globOrOpts?, opts?)`,
			},
			{
				name:       "findSymbol_object_glob",
				code:       `fs.findSymbol("a.go", { glob: "Alpha" })`,
				wantSubstr: `fs.findSymbol: globPattern "Alpha" matched 0 files, while first arg "a.go" is an existing path — arguments look swapped; signature is fs.findSymbol(name, globOrOpts?, opts?)`,
			},
			{
				name:       "callers_positional",
				code:       `fs.callers("a.go", "Beta")`,
				wantSubstr: `fs.callers: globPattern "Beta" matched 0 files, while first arg "a.go" is an existing path — arguments look swapped; signature is fs.callers(symbol, globOrOpts?, opts?)`,
			},
			{
				name:       "callers_object_glob",
				code:       `fs.callers("a.go", { path: "Beta" })`,
				wantSubstr: `fs.callers: globPattern "Beta" matched 0 files, while first arg "a.go" is an existing path — arguments look swapped; signature is fs.callers(symbol, globOrOpts?, opts?)`,
			},
		}
		for _, tc := range swappedCases {
			t.Run(tc.name, func(t *testing.T) {
				res := runCodeExec(ExecRequest{
					Cwd:      ws,
					ReadOnly: true,
					Code:     tc.code,
				})
				if res.Error == "" {
					t.Fatalf("%s: expected TypeError, got nil error (result=%#v)", tc.code, res.Result)
				}
				if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.wantSubstr) {
					t.Fatalf("%s: expected TypeError containing %q, got %q", tc.code, tc.wantSubstr, res.Error)
				}
			})
		}

		// Valid calls, zero-hit searches on matching globs, and symlink paths keep their current behavior.
		symWs := t.TempDir()
		if err := os.WriteFile(filepath.Join(symWs, "a.go"), []byte("package demo\n\nfunc Alpha() int {\n\treturn Beta()\n}\n\nfunc Beta() int {\n\treturn 42\n}\n"), 0644); err != nil {
			t.Fatal(err)
		}
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "outside.go"), []byte("package out\n\nfunc Secret() {}\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, "outside.go"), filepath.Join(symWs, "link.go")); err != nil {
			t.Fatal(err)
		}

		res := runCodeExec(ExecRequest{
			Cwd:      symWs,
			ReadOnly: true,
			Code: `
				return {
					findValid: fs.findSymbol("Alpha", "a.go").length,
					findNoGlob: fs.findSymbol("Alpha").length,
					findZeroHit: fs.findSymbol("NoSuchSymbol", "a.go").length,
					findSymlink: fs.findSymbol("link.go", "Secret").length,
					callersValid: fs.callers("Beta", "a.go").length,
					callersNoGlob: fs.callers("Beta").length,
					callersZeroHit: fs.callers("NoSuchSymbol", "a.go").length,
					callersSymlink: fs.callers("link.go", "Secret").length,
				};
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error for valid/zero-hit/symlink cases: %s", res.Error)
		}
		m := res.Result.(map[string]any)
		for k, want := range map[string]int64{
			"findValid":      1,
			"findNoGlob":     1,
			"findZeroHit":    0,
			"findSymlink":    0,
			"callersValid":   1,
			"callersNoGlob":  1,
			"callersZeroHit": 0,
			"callersSymlink": 0,
		} {
			if got, ok := m[k].(int64); !ok || got != want {
				t.Errorf("%s = %#v, want %d", k, m[k], want)
			}
		}
	})
}

func TestReadOnlyAndShellDisabledErrorHints(t *testing.T) {
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("hello\nworld\n"), 0644); err != nil {
		t.Fatal(err)
	}

	t.Run("code_read_fs_write_methods_hint_code_exec", func(t *testing.T) {
		cases := []struct {
			method string
			code   string
		}{
			{"edit", `fs.edit("a.txt", "hello", "hi")`},
			{"replaceAll", `fs.replaceAll("a.txt", "hello", "hi")`},
			{"editLines", `fs.editLines("a.txt", 1, 1, "hi")`},
			{"write", `fs.write("b.txt", "hi")`},
			{"append", `fs.append("a.txt", "more\n")`},
			{"commit", `fs.commit()`},
			{"revert", `fs.revert()`},
			{"write", `fs["write"]("b.txt", "hi")`},
		}
		for _, tc := range cases {
			res := runCodeExec(ExecRequest{
				Cwd:      ws,
				ReadOnly: true,
				Code:     tc.code,
			})
			if res.Error == "" {
				t.Fatalf("%s: expected error, got nil (result=%#v)", tc.code, res.Result)
			}
			if !strings.Contains(res.Error, "TypeError: Object has no member '"+tc.method+"'") {
				t.Errorf("%s: expected Goja missing-member TypeError, got %q", tc.code, res.Error)
			}
			if !strings.Contains(res.Error, "[hint:") || !strings.Contains(res.Error, "code_exec") || !strings.Contains(res.Error, "fs."+tc.method) {
				t.Errorf("%s: expected read-only code_exec hint for fs.%s, got %q", tc.code, tc.method, res.Error)
			}
		}
	})

	t.Run("code_read_sh_and_dollar_hint_code_exec", func(t *testing.T) {
		cases := []string{
			`sh.run("echo hi")`,
			`sh.check("true")`,
			`sh["run"]("echo hi")`,
			"sh.$`echo hi`",
			"$`echo hi`",
			`$("echo hi")`,
		}
		for _, code := range cases {
			res := runCodeExec(ExecRequest{
				Cwd:      ws,
				ReadOnly: true,
				Code:     code,
			})
			if res.Error == "" {
				t.Fatalf("%s: expected error, got nil (result=%#v)", code, res.Result)
			}
			if !strings.Contains(res.Error, "TypeError") {
				t.Errorf("%s: expected TypeError, got %q", code, res.Error)
			}
			if !strings.Contains(res.Error, "[hint:") || !strings.Contains(res.Error, "code_read") || !strings.Contains(res.Error, "code_exec") {
				t.Errorf("%s: expected code_read/code_exec shell hint, got %q", code, res.Error)
			}
		}
	})

	t.Run("code_exec_allowShell_false_dollar_hints_allowShell", func(t *testing.T) {
		allowShellFalse := false
		for _, code := range []string{"$`echo hi`", `$("echo hi")`} {
			res := runCodeExec(ExecRequest{
				Cwd:        ws,
				ReadOnly:   false,
				AllowShell: &allowShellFalse,
				Code:       code,
			})
			if res.Error == "" {
				t.Fatalf("%s: expected error, got nil (result=%#v)", code, res.Result)
			}
			if !strings.Contains(res.Error, "TypeError: Value is not an object: undefined") {
				t.Errorf("%s: expected undefined call TypeError, got %q", code, res.Error)
			}
			if !strings.Contains(res.Error, "[hint:") || !strings.Contains(res.Error, "allowShell: true") {
				t.Errorf("%s: expected allowShell: true hint, got %q", code, res.Error)
			}
		}
	})

	t.Run("unrelated_user_objects_do_not_receive_mode_hints", func(t *testing.T) {
		readOnlyCases := []string{
			`const customObj = {}; customObj.write("a.txt", "hi")`,
			`const myfs = {}; myfs.write("a.txt", "hi")`,
			`const wrap = { fs: {} }; wrap.fs.write("a.txt", "hi")`,
			`let u; u.run("echo hi")`,
			`let mysh; mysh.run("echo hi")`,
			`let u; u()`,
		}
		for _, code := range readOnlyCases {
			res := runCodeExec(ExecRequest{
				Cwd:      ws,
				ReadOnly: true,
				Code:     code,
			})
			if res.Error == "" || !strings.Contains(res.Error, "TypeError") {
				t.Fatalf("%s: expected TypeError, got %q", code, res.Error)
			}
			if strings.Contains(res.Error, "[hint:") {
				t.Errorf("%s: unexpected hint on unrelated user-object TypeError: %q", code, res.Error)
			}
		}

		allowShellFalse := false
		execNoShellCases := []string{
			`let u; u()`,
			`const obj = {}; obj.$()`,
		}
		for _, code := range execNoShellCases {
			res := runCodeExec(ExecRequest{
				Cwd:        ws,
				ReadOnly:   false,
				AllowShell: &allowShellFalse,
				Code:       code,
			})
			if res.Error == "" || !strings.Contains(res.Error, "TypeError") {
				t.Fatalf("%s: expected TypeError, got %q", code, res.Error)
			}
			if strings.Contains(res.Error, "[hint:") {
				t.Errorf("%s: unexpected hint on unrelated user-object TypeError: %q", code, res.Error)
			}
		}
	})

	t.Run("code_exec_dryRun_dollar_hints_dryRun_not_allowShell", func(t *testing.T) {
		allowShellTrue := true
		for _, code := range []string{"$`echo hi`", `$("echo hi")`} {
			res := runCodeExec(ExecRequest{
				Cwd:        ws,
				ReadOnly:   false,
				DryRun:     true,
				AllowShell: &allowShellTrue,
				Code:       code,
			})
			if res.Error == "" {
				t.Fatalf("%s: expected error, got nil (result=%#v)", code, res.Result)
			}
			if !strings.Contains(res.Error, "TypeError: Value is not an object: undefined") {
				t.Errorf("%s: expected undefined call TypeError, got %q", code, res.Error)
			}
			if !strings.Contains(res.Error, "[hint:") || !strings.Contains(res.Error, "dryRun: true") {
				t.Errorf("%s: expected dry-run hint, got %q", code, res.Error)
			}
			if strings.Contains(res.Error, "allowShell is false") {
				t.Errorf("%s: unexpected contradictory allowShell-is-false hint in dry-run mode: %q", code, res.Error)
			}
		}

		// code_read with dryRun=true must keep emitting the read-only code_exec hint.
		resRO := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			DryRun:   true,
			Code:     "$`echo hi`",
		})
		if !strings.Contains(resRO.Error, "[hint:") || !strings.Contains(resRO.Error, "code_read") || !strings.Contains(resRO.Error, "code_exec") {
			t.Errorf("code_read with dryRun=true: expected read-only code_exec hint, got %q", resRO.Error)
		}

		// Unrelated undefined calls in dryRun=true must not receive a hint.
		for _, code := range []string{`let u; u()`, `const obj = {}; obj.$()`} {
			res := runCodeExec(ExecRequest{
				Cwd:        ws,
				ReadOnly:   false,
				DryRun:     true,
				AllowShell: &allowShellTrue,
				Code:       code,
			})
			if res.Error == "" || !strings.Contains(res.Error, "TypeError") {
				t.Fatalf("%s: expected TypeError, got %q", code, res.Error)
			}
			if strings.Contains(res.Error, "[hint:") {
				t.Errorf("%s: unexpected hint on unrelated TypeError in dryRun=true: %q", code, res.Error)
			}
		}
	})

	t.Run("disabled_net_fetch_hints_allow_fetch_without_false_positives", func(t *testing.T) {
		prev := getGlobalNetPolicy()
		setGlobalNetPolicy(nil)
		defer setGlobalNetPolicy(prev)

		for _, readOnly := range []bool{true, false} {
			for _, code := range []string{
				`net.fetch("https://example.com")`,
				`net["fetch"]("https://example.com")`,
			} {
				res := runCodeExec(ExecRequest{
					Cwd:      ws,
					ReadOnly: readOnly,
					Code:     code,
				})
				if res.Error == "" {
					t.Fatalf("readOnly=%v %s: expected error, got nil", readOnly, code)
				}
				if !strings.Contains(res.Error, "TypeError: Cannot read property 'fetch' of undefined") {
					t.Errorf("readOnly=%v %s: expected undefined property TypeError, got %q", readOnly, code, res.Error)
				}
				if !strings.Contains(res.Error, "[hint:") || !strings.Contains(res.Error, "-allow-fetch") {
					t.Errorf("readOnly=%v %s: expected -allow-fetch hint, got %q", readOnly, code, res.Error)
				}
			}

			// Unrelated undefined .fetch calls must not receive the net.fetch hint.
			for _, code := range []string{
				`let u; u.fetch("https://example.com")`,
				`let mynet; mynet.fetch("https://example.com")`,
				`const wrap = { net: undefined }; wrap.net.fetch("https://example.com")`,
			} {
				res := runCodeExec(ExecRequest{
					Cwd:      ws,
					ReadOnly: readOnly,
					Code:     code,
				})
				if res.Error == "" || !strings.Contains(res.Error, "TypeError") {
					t.Fatalf("readOnly=%v %s: expected TypeError, got %q", readOnly, code, res.Error)
				}
				if strings.Contains(res.Error, "[hint:") {
					t.Errorf("readOnly=%v %s: unexpected hint on unrelated .fetch TypeError: %q", readOnly, code, res.Error)
				}
			}
		}

		// When network is enabled, unrelated undefined .fetch calls must not receive the disabled-net hint even if net.fetch is referenced.
		setGlobalNetPolicy(&netPolicy{Enabled: true, AllowHosts: []string{"example.com"}})
		resEnabled := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: false,
			Code:     `let u; if (false) { net.fetch("https://example.com"); } u.fetch("https://example.com");`,
		})
		if resEnabled.Error == "" || !strings.Contains(resEnabled.Error, "TypeError") {
			t.Fatalf("expected TypeError when net enabled, got %q", resEnabled.Error)
		}
		if strings.Contains(resEnabled.Error, "[hint:") {
			t.Errorf("unexpected hint when net is enabled: %q", resEnabled.Error)
		}
	})

	t.Run("persistent_session_rebinds_top_level_lexical_declarations", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			turn1 string
			turn2 string
			want2 any
		}{
			{"const", `const x = 1; x + 10`, `const x = 2; x + 20`, int64(22)},
			{"let", `let y = 1; y + 10`, `let y = 3; y + 30`, int64(33)},
			{"const_persists_when_read", `const kept = [10, 20]; kept.length`, `kept[0] + kept[1]`, int64(30)},
			{"class", `class Box { constructor(v) { this.v = v; } } new Box(1).v`, `class Box { constructor(v) { this.v = v * 2; } } new Box(4).v`, int64(8)},
			{"class_persists_when_read", `class Pair { constructor(a, b) { this.s = a + b; } } new Pair(1, 2).s`, `new Pair(3, 4).s`, int64(7)},
			{"const_then_var", `const z = 5; z`, `var z = 9; z`, int64(9)},
			{"destructure_const", `const { a, b } = { a: 1, b: 2 }; a + b`, `const { a, b } = { a: 10, b: 20 }; a + b`, int64(30)},
			{"utf8_prefix_and_comment", "// 🚀 emoji\nconst c = 1; c // comment", "// 🚀 emoji\nconst c = 2; c // comment", int64(2)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sid := "lex-rebind-" + tc.name
				res1 := runCodeExec(ExecRequest{
					Cwd:          ws,
					SessionId:    sid,
					ResetSession: true,
					Code:         tc.turn1,
				})
				if res1.Error != "" {
					t.Fatalf("turn 1 failed: %s", res1.Error)
				}
				res2 := runCodeExec(ExecRequest{
					Cwd:       ws,
					SessionId: sid,
					Code:      tc.turn2,
				})
				if res2.Error != "" {
					t.Fatalf("turn 2 unexpected error: %s", res2.Error)
				}
				if res2.Result != tc.want2 {
					t.Fatalf("turn 2 result = %#v, want %#v", res2.Result, tc.want2)
				}
			})
		}

		// var and function declarations still persist across turns alongside const, and inner for-let keeps per-iteration binding.
		sidPersist := "lex-rebind-var-fn-persist"
		r1 := runCodeExec(ExecRequest{
			Cwd:          ws,
			SessionId:    sidPersist,
			ResetSession: true,
			Code:         `const step = 10; var saved = step + 5; function addSaved(n) { return saved + n; } saved`,
		})
		if r1.Error != "" || r1.Result != int64(15) {
			t.Fatalf("var/fn turn 1 failed: err=%q res=%#v", r1.Error, r1.Result)
		}
		r2 := runCodeExec(ExecRequest{
			Cwd:       ws,
			SessionId: sidPersist,
			Code:      `const step = 99; const fns = []; for (let i = 0; i < 3; i++) fns.push(() => i); addSaved(step) + fns[0]() + fns[2]()`,
		})
		if r2.Error != "" || r2.Result != int64(116) {
			t.Fatalf("var/fn turn 2 failed: err=%q res=%#v", r2.Error, r2.Result)
		}

		// Leading "use strict" directive prologue stays active when top-level const is rewritten.
		sidStrict := "lex-rebind-strict"
		rs1 := runCodeExec(ExecRequest{
			Cwd:          ws,
			SessionId:    sidStrict,
			ResetSession: true,
			Code:         "\"use strict\"\nconst a = 1\na + 2",
		})
		if rs1.Error != "" || rs1.Result != int64(3) {
			t.Fatalf("strict turn 1 failed: err=%q res=%#v", rs1.Error, rs1.Result)
		}
		rs2 := runCodeExec(ExecRequest{
			Cwd:       ws,
			SessionId: sidStrict,
			Code:      "\"use strict\"; const a = 2; undeclaredVar = a;",
		})
		if rs2.Error == "" || !strings.Contains(rs2.Error, "ReferenceError") {
			t.Fatalf("strict turn 2 expected ReferenceError for undeclared assignment, got err=%q res=%#v", rs2.Error, rs2.Result)
		}

		// Same-turn duplicate const still fails with SyntaxError and emits no misleading hint.
		sidDup := "lex-rebind-same-turn-dup"
		rDup := runCodeExec(ExecRequest{
			Cwd:          ws,
			SessionId:    sidDup,
			ResetSession: true,
			Code:         `const dup = 1; const dup = 2;`,
		})
		if rDup.Error == "" || !strings.Contains(rDup.Error, "has already been declared") {
			t.Fatalf("same-turn duplicate expected 'has already been declared', got %q", rDup.Error)
		}
		if strings.Contains(rDup.Error, "[hint:") {
			t.Errorf("same-turn duplicate should not emit stale hint, got %q", rDup.Error)
		}
	})

	t.Run("readLines_array_method_typeerror_emits_hint", func(t *testing.T) {
		for _, readOnly := range []bool{true, false} {
			res := runCodeExec(ExecRequest{
				Cwd:      ws,
				ReadOnly: readOnly,
				Code:     `const lines = fs.readLines("a.txt", 1, 5); return lines.join("\n");`,
			})
			if res.Error == "" || !strings.Contains(res.Error, "Object has no member 'join'") {
				t.Fatalf("readOnly=%v expected missing member 'join' TypeError, got %q", readOnly, res.Error)
			}
			if !strings.Contains(res.Error, "fs.readLines returns a numbered string, not an array") {
				t.Errorf("readOnly=%v expected readLines string hint, got %q", readOnly, res.Error)
			}
			if got := strings.Count(res.Error, "[hint:"); got != 1 {
				t.Errorf("readOnly=%v expected 1 [hint: line, got %d in %q", readOnly, got, res.Error)
			}
		}

		// Unrelated missing member without fs.readLines must not emit the readLines hint.
		resOther := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code:     `const s = "hello"; return s.join(",");`,
		})
		if resOther.Error == "" || strings.Contains(resOther.Error, "fs.readLines") {
			t.Errorf("unrelated string .join() should not emit readLines hint, got %q", resOther.Error)
		}
	})

	t.Run("typeof_contracts_preserved", func(t *testing.T) {
		resRO := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code: `return {
				edit: typeof fs.edit,
				replaceAll: typeof fs.replaceAll,
				editLines: typeof fs.editLines,
				write: typeof fs.write,
				append: typeof fs.append,
				commit: typeof fs.commit,
				revert: typeof fs.revert,
				sh: typeof sh,
				dollar: typeof $,
			};`,
		})
		if resRO.Error != "" {
			t.Fatalf("code_read typeof check failed: %s", resRO.Error)
		}
		for k, v := range resRO.Result.(map[string]any) {
			if v != "undefined" {
				t.Errorf("code_read typeof %s = %#v, want \"undefined\"", k, v)
			}
		}

		allowShellFalse := false
		resExec := runCodeExec(ExecRequest{
			Cwd:        ws,
			ReadOnly:   false,
			AllowShell: &allowShellFalse,
			Code:       `return { sh: typeof sh, dollar: typeof $ };`,
		})
		if resExec.Error != "" {
			t.Fatalf("code_exec typeof check failed: %s", resExec.Error)
		}
		m := resExec.Result.(map[string]any)
		if m["sh"] != "object" || m["dollar"] != "undefined" {
			t.Errorf("code_exec allowShell=false typeofs = %#v, want sh=object dollar=undefined", m)
		}
	})
}

func TestLooksLikeGlobPattern(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"*.go", true},
		{"pkg/*.go", true},
		{"pkg/**/*.go", true},
		{"pkg/?.go", true},
		{"pkg/{a,b}.go", true},
		{"{*.go,*.ts}", true},
		{"", false},
		{"a.go", false},
		{"Alpha", false},
		{"pkg/.*go", false},
		{"foo.*bar", false},
		{"^func", false},
		{"func$", false},
		{"(foo|bar)", false},
		{"foo|bar", false},
		{"foo+", false},
		{"a{2}", false},
		{"a{2,5}", false},
		{"{unclosed,a", false},
		{"}bad{a,b}", false},
	}
	for _, tc := range cases {
		if got := looksLikeGlobPattern(tc.in); got != tc.want {
			t.Errorf("looksLikeGlobPattern(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestSwappedGlobArgsGuard(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "pkg", "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "a.go"), []byte("package root\n\nfunc Alpha() int { return Beta() }\nfunc Beta() int { return 1 }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "pkg", "b.go"), []byte("package pkg\n\nfunc Alpha() int { return Beta() }\nfunc Beta() int { return 2 }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "pkg", "sub", "c.go"), []byte("package sub\n\nfunc Alpha() int { return Beta() }\nfunc Beta() int { return 3 }\n"), 0644); err != nil {
		t.Fatal(err)
	}

	swappedCases := []struct {
		name    string
		code    string
		wantSig string
	}{
		{"grep_pkg_star", `fs.grep("pkg/*.go", "Alpha")`, `fs.grep(regex, globOrOpts?, optsOrMaxHits?)`},
		{"grep_leading_star", `fs.grep("*.go", "Alpha")`, `fs.grep(regex, globOrOpts?, optsOrMaxHits?)`},
		{"grep_double_star", `fs.grep("pkg/**/*.go", "Alpha")`, `fs.grep(regex, globOrOpts?, optsOrMaxHits?)`},
		{"grep_brace_glob", `fs.grep("pkg/{b,other}.go", "Alpha")`, `fs.grep(regex, globOrOpts?, optsOrMaxHits?)`},
		{"grep_object_glob_ignoreCase", `fs.grep("pkg/*.go", { glob: "Alpha", ignoreCase: true })`, `fs.grep(regex, globOrOpts?, optsOrMaxHits?)`},
		{"grepFn_pkg_star", `fs.grepFn("pkg/*.go", "Alpha")`, `fs.grepFn(regex, globOrOpts?, optsOrMaxFns?)`},
		{"grepFn_leading_star", `fs.grepFn("*.go", "Alpha")`, `fs.grepFn(regex, globOrOpts?, optsOrMaxFns?)`},
		{"grepFn_double_star", `fs.grepFn("pkg/**/*.go", "Alpha")`, `fs.grepFn(regex, globOrOpts?, optsOrMaxFns?)`},
		{"grepFn_object_glob", `fs.grepFn("*.go", { glob: "Alpha" })`, `fs.grepFn(regex, globOrOpts?, optsOrMaxFns?)`},
		{"findSymbol_pkg_star", `fs.findSymbol("pkg/*.go", "Alpha")`, `fs.findSymbol(name, globOrOpts?, opts?)`},
		{"findSymbol_leading_star", `fs.findSymbol("*.go", "Alpha")`, `fs.findSymbol(name, globOrOpts?, opts?)`},
		{"findSymbol_double_star", `fs.findSymbol("pkg/**/*.go", "Alpha")`, `fs.findSymbol(name, globOrOpts?, opts?)`},
		{"findSymbol_object_glob", `fs.findSymbol("pkg/*.go", { glob: "Alpha" })`, `fs.findSymbol(name, globOrOpts?, opts?)`},
		{"callers_pkg_star", `fs.callers("pkg/*.go", "Beta")`, `fs.callers(symbol, globOrOpts?, opts?)`},
		{"callers_leading_star", `fs.callers("*.go", "Beta")`, `fs.callers(symbol, globOrOpts?, opts?)`},
		{"callers_double_star", `fs.callers("pkg/**/*.go", "Beta")`, `fs.callers(symbol, globOrOpts?, opts?)`},
		{"callers_object_glob", `fs.callers("pkg/*.go", { glob: "Beta" })`, `fs.callers(symbol, globOrOpts?, opts?)`},
	}
	for _, tc := range swappedCases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: tc.code})
			if res.Error == "" {
				t.Fatalf("%s: expected TypeError, got nil error (result=%#v)", tc.code, res.Result)
			}
			if !strings.Contains(res.Error, "TypeError") ||
				!strings.Contains(res.Error, "arguments look swapped") ||
				!strings.Contains(res.Error, tc.wantSig) {
				t.Fatalf("%s: expected swapped-args TypeError with sig %q, got %q", tc.code, tc.wantSig, res.Error)
			}
		})
	}

	t.Run("non_swapped_zero_hit_controls", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      ws,
			ReadOnly: true,
			Code: `
				return {
					grepRegExpGlob: fs.grep(/pkg\/*.go/, "Alpha").length,
					grepRegExpLiteral: fs.grep(/a.go/, "Alpha").length,
					grepFnRegExpGlob: fs.grepFn(/pkg\/*.go/, "Alpha").length,
					grepRegexDotStar: fs.grep("pkg/.*go", "Alpha").length,
					grepRegexAnchor: fs.grep("^Alpha$", "NonExistent").length,
					grepRegexAlt: fs.grep("(Alpha|Beta)", "NonExistent").length,
					grepRegexPlus: fs.grep("Alpha+", "NonExistent").length,
					grepValidGlobZeroHit: fs.grep("pkg/*.go", "pkg/*.go").length,
					grepLiteralZeroHit: fs.grep("a.go", "*.go").length,
					grepFnZeroHit: fs.grepFn("a.go", "*.go").length,
					grepMissingGlob: fs.grep("pkg/*.rs", "Alpha").length,
					findSymbolZeroHit: fs.findSymbol("NoSuch", "pkg/*.go").length,
					callersZeroHit: fs.callers("NoSuch", "pkg/*.go").length,
				};
			`,
		})
		if res.Error != "" {
			t.Fatalf("unexpected error for non-swapped controls: %s", res.Error)
		}
		m := res.Result.(map[string]any)
		for k, v := range m {
			if got, ok := v.(int64); !ok || got != 0 {
				t.Errorf("%s = %#v, want 0", k, v)
			}
		}
	})

	t.Run("genuine_invalid_regex_controls", func(t *testing.T) {
		invalidCases := []string{
			`fs.grep("*.go")`,
			`fs.grep("*.go", "pkg/*.go")`,
			`fs.grep("*.rs", "Alpha")`,
			`fs.grep("[invalid", "Alpha")`,
			`fs.grepFn("*.go")`,
			`fs.grepFn("*.go", "pkg/*.go")`,
			`fs.grepFn("[invalid", "Alpha")`,
		}
		for _, code := range invalidCases {
			res := runCodeExec(ExecRequest{Cwd: ws, ReadOnly: true, Code: code})
			if res.Error == "" {
				t.Fatalf("%s: expected invalid regex error, got nil error", code)
			}
			if !strings.Contains(res.Error, "invalid regex") {
				t.Fatalf("%s: expected invalid regex error, got %q", code, res.Error)
			}
			if strings.Contains(res.Error, "arguments look swapped") {
				t.Fatalf("%s: unexpectedly reported swapped arguments: %q", code, res.Error)
			}
		}
	})
}

func fmtSprint(v any) string {
	switch s := v.(type) {
	case []any:
		parts := make([]string, len(s))
		for i, item := range s {
			parts[i] = fmtSprint(item)
		}
		return "[" + strings.Join(parts, " ") + "]"
	default:
		return strings.TrimSpace(toStringAny(v))
	}
}

func toStringAny(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case int64:
		return strconvItoa64(x)
	case int:
		return strconvItoa64(int64(x))
	default:
		return ""
	}
}

func strconvItoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func toStringSlice(v any) []string {
	if s, ok := v.([]string); ok {
		return s
	}
	raw, _ := v.([]any)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
