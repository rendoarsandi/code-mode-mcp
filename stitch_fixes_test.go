package main

import (
	"archive/zip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGrepFnAndZipGrepRegexFlags(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "sample.go"), "package demo\nfunc AlphaHelper() int {\n\treturn 42\n}\n")

	zipPath := filepath.Join(dir, "arc.zip")
	zf, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zf)
	w, err := zw.Create("notes.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("Hello AlphaHelper World\n")); err != nil {
		t.Fatal(err)
	}
	wb, err := zw.Create("blob.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wb.Write([]byte("prefix\x00BETA_TOKEN\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zf.Close(); err != nil {
		t.Fatal(err)
	}

	res := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: "({\n" +
			"  gfNone: fs.grepFn('alphahelper', '*.go').length,\n" +
			"  gfIC: fs.grepFn('alphahelper', '*.go', { ignoreCase: true }).length,\n" +
			"  gfFlag: fs.grepFn('alphahelper', '*.go', { flags: 'i' }).length,\n" +
			"  zgNone: zip.grep('arc.zip', 'alphahelper').length,\n" +
			"  zgIC: zip.grep('arc.zip', 'alphahelper', { ignoreCase: true }).length,\n" +
			"  zgFlag: zip.grep('arc.zip', 'alphahelper', { flags: 'i' }).length,\n" +
			"  zgBinSkip: zip.grep('arc.zip', 'beta_token', { ignoreCase: true }).length,\n" +
			"  zgBinInc: zip.grep('arc.zip', 'beta_token', { ignoreCase: true, includeBinary: true }).length,\n" +
			"})",
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	if m["gfNone"] != int64(0) || m["gfIC"] != int64(1) || m["gfFlag"] != int64(1) ||
		m["zgNone"] != int64(0) || m["zgIC"] != int64(1) || m["zgFlag"] != int64(1) ||
		m["zgBinSkip"] != int64(0) || m["zgBinInc"] != int64(1) {
		t.Fatalf("unexpected grep flags results: %#v", m)
	}

	swapRes := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `fs.grepFn("sample.go", "AlphaHelper")`,
	})
	if !strings.Contains(swapRes.Error, "arguments look swapped") {
		t.Fatalf("expected swapped-arg error for fs.grepFn, got: %q", swapRes.Error)
	}
}

func TestParseRegexArgErrorLabels(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "a.go"), "package demo\n")

	cases := []struct {
		name       string
		readOnly   bool
		code       string
		wantSubstr string
	}{
		{"zip.grep pattern number", true, "zip.grep('a.zip', 123)", "pattern must be a string or RegExp"},
		{"zip.grep pattern undefined", true, "zip.grep('a.zip', undefined)", "requires a string or RegExp as pattern"},
		{"zip.grep pattern null", true, "zip.grep('a.zip', null)", "requires a string or RegExp as pattern"},
		{"zip.grep pattern object", true, "zip.grep('a.zip', {})", "pattern must be a string or RegExp"},
		{"fs.grepMany item number", true, "fs.grepMany([123], '*.go')", "item 0 must be a string or RegExp"},
		{"fs.grepMany object pattern number", true, "fs.grepMany([{ pattern: 123 }], '*.go')", "item 0 pattern must be a string or RegExp"},
		{"fs.grepMany object pattern undefined", true, "fs.grepMany([{ pattern: undefined }], '*.go')", "item 0 missing pattern"},
		{"fs.grepMany object pattern null", true, "fs.grepMany([{ pattern: null }], '*.go')", "item 0 missing pattern"},
		{"fs.grepMany object pattern object", true, "fs.grepMany([{ pattern: {} }], '*.go')", "item 0 pattern must be a string or RegExp"},
		{"sh.run grep number", false, "sh.run('echo hi', { grep: 123 })", "grep option must be a string or RegExp"},
		{"sh.run grep object", false, "sh.run('echo hi', { grep: {} })", "grep option must be a string or RegExp"},
		{"sh.check filter option number", false, "sh.check('echo hi', { filter: 123 })", "filter option must be a string or RegExp"},
		{"sh.check filter option object", false, "sh.check('echo hi', { filter: {} })", "filter option must be a string or RegExp"},
		{"sh.check filter arg number", false, "sh.check('echo hi', 123)", "filter argument must be a string or RegExp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{Cwd: dir, ReadOnly: tc.readOnly, Code: tc.code})
			if !strings.Contains(res.Error, "TypeError") || !strings.Contains(res.Error, tc.wantSubstr) {
				t.Fatalf("got err=%q, want TypeError containing %q", res.Error, tc.wantSubstr)
			}
			if strings.Contains(res.Error, "first argument") || strings.Contains(res.Error, "argument 1") {
				t.Fatalf("misleading arg-1 message in err=%q", res.Error)
			}
		})
	}
}

func TestStrictGojaValidationFixes(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "sample.go"), "package demo\nfunc Alpha() {}\n")

	cases := []struct {
		name       string
		code       string
		wantSubstr string
	}{
		{"fs.edit regexp target", "fs.edit('sample.go', /Alpha/, 'Beta')", "target must be a literal string, not a RegExp"},
		{"fs.edit obj regexp target", "fs.edit('sample.go', { target: /Alpha/, replacement: 'Beta' })", "target must be a literal string, not a RegExp"},
		{"fs.edit primitive opts", "fs.edit('sample.go', 'Alpha', 'Beta', 'bad')", "opts must be a plain object"},
		{"fs.replaceAll error prefix", "fs.replaceAll('sample.go', 'Missing', 'Beta')", "fs.replaceAll:"},
		{"fs.replaceAll multi non-plain", "fs.replaceAll('sample.go', ['bad'])", "fs.replaceAll edit[0] must be a plain object"},
		{"fs.replaceAll multi error prefix", "fs.replaceAll('sample.go', [{ target: 'Missing', replacement: 'Beta' }])", "fs.replaceAll: edit[0]"},
		{"fs.editLines NaN start", "fs.editLines('sample.go', NaN, 2, 'x')", "startLine must be a positive finite integer"},
		{"fs.editLines string end", "fs.editLines('sample.go', 1, '2', 'x')", "endLine must be a positive finite integer"},
		{"fs.editLines float start", "fs.editLines('sample.go', 1.5, 2, 'x')", "startLine must be a positive finite integer"},
		{"fs.editLines primitive opts", "fs.editLines('sample.go', 1, 1, 'x', 'bad')", "opts must be a plain object"},
		{"sh.spawn args array", "sh.spawn('echo', ['hi'])", "not an args array"},
		{"sh.spawn primitive opts", "sh.spawn('echo hi', 'bad')", "opts must be a plain object"},
		{"fs.readFnAt NaN line", "fs.readFnAt('sample.go', NaN)", "line must be a positive finite integer"},
		{"fs.readFnAt float maxLines", "fs.readFnAt('sample.go', 2, 1.5)", "maxLines must be a positive finite integer"},
		{"fs.readFn string maxLines", "fs.readFn('sample.go', 'Alpha', '10')", "maxLines must be a positive finite integer"},
		{"fs.readSmart primitive opts", "fs.readSmart('sample.go', 'bad')", "opts must be a plain object"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{Cwd: dir, Code: tc.code})
			if !strings.Contains(res.Error, tc.wantSubstr) {
				t.Fatalf("code=%s got err=%q, want substring %q", tc.code, res.Error, tc.wantSubstr)
			}
		})
	}
}

func TestGojaToJSONOmitsEmptyFields(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "sample.go"), "package demo\nfunc Alpha() int {\n\treturn 1\n}\n")

	res := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: "({\n" +
			"  rf: JSON.stringify(fs.readFn('sample.go', 'Alpha')),\n" +
			"  gf: JSON.stringify(fs.grepFn('Alpha', '*.go')[0]),\n" +
			"  sh: JSON.stringify(fs.findSymbol('Alpha', '*.go')[0]),\n" +
			"  rm: JSON.stringify(fs.readMany(['missing.go'])[0]),\n" +
			"  gm: JSON.stringify(fs.grepMany(['Alpha'], '*.go')[0]),\n" +
			"})",
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	checkKeys := func(label string, raw any, absent []string, present []string) {
		t.Helper()
		s, ok := raw.(string)
		if !ok {
			t.Fatalf("%s: expected string, got %#v", label, raw)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(s), &obj); err != nil {
			t.Fatalf("%s: invalid JSON %q: %v", label, s, err)
		}
		for _, k := range absent {
			if _, exists := obj[k]; exists {
				t.Fatalf("%s: expected key %q omitted, got %s", label, k, s)
			}
		}
		for _, k := range present {
			if _, exists := obj[k]; !exists {
				t.Fatalf("%s: expected key %q present, got %s", label, k, s)
			}
		}
	}
	checkKeys("readFn", m["rf"], []string{"receiver", "signature", "truncated", "matches", "suggestions"}, []string{"found", "file", "symbol", "startLine", "endLine", "text"})
	checkKeys("grepFn", m["gf"], []string{"receiver", "signature", "truncated"}, []string{"found", "file", "symbol", "startLine", "endLine", "hitLines", "text"})
	checkKeys("findSymbol", m["sh"], []string{"receiver", "signature", "truncated", "text"}, []string{"file", "name", "kind", "line", "endLine"})
	checkKeys("readMany", m["rm"], []string{"size", "lines", "startLine", "endLine", "text", "truncated"}, []string{"path", "exists", "error"})
	checkKeys("grepMany", m["gm"], []string{"name", "truncated", "skippedLargeFiles"}, []string{"pattern", "count", "hits"})

	// Also check JobSummary.ToJSON omits empty tail.
	jsRes := runCodeExec(ExecRequest{
		Cwd:  dir,
		Code: "var j = sh.spawn('true'); sh.wait(j.jobId, 2000); var arr = sh.jobs().filter(function(x){ return x.id === j.jobId; }); JSON.stringify(arr[0]);",
	})
	if jsRes.Error != "" {
		t.Fatalf("job summary error: %s", jsRes.Error)
	}
	checkKeys("JobSummary", jsRes.Result, []string{"tail"}, []string{"id", "cmd", "running", "code", "elapsedMs", "bytes"})
}
