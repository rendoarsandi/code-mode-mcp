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
		{"sh.check filter arg number", false, "sh.check('echo hi', 123)", "second argument must be an options object, regex string, or RegExp"},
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

func TestStitchSingleReadFnAndShJobsLazyViews(t *testing.T) {
	dir := t.TempDir()
	goSrc := "package p\n\nfunc Alpha() int {\n\treturn 42\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(goSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Spread + JSON.stringify, Object.keys parity (no toJSON, zero optional fields omitted),
	//    and property Set/Delete mutations on single fs.readFn, fs.readFnAt, and sh.jobs()[0].
	res := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
			const batchRF = fs.readFn("a.go", ["Alpha"])[0];
			const singleRF = fs.readFn("a.go", "Alpha");
			const atRF = fs.readFnAt("a.go", 4);

			const jQuiet = sh.spawn("true");
			sh.wait(jQuiet.jobId, 2000);
			const jLoud = sh.spawn("echo hello_tail");
			sh.wait(jLoud.jobId, 2000);
			const allJobs = sh.jobs();
			const quietJob = allJobs.find(x => x.id === jQuiet.jobId);
			const loudJob = allJobs.find(x => x.id === jLoud.jobId);

			const check = (name, obj) => {
				const keys = Object.keys(obj);
				if (keys.includes("toJSON")) throw new Error(name + ": leaked toJSON in Object.keys");
				const spread = JSON.parse(JSON.stringify({ ...obj, customTag: "KEEP_ME" }));
				if (spread.customTag !== "KEEP_ME") throw new Error(name + ": spread dropped customTag");
				return { keys, spread };
			};

			const batchInfo = check("batchRF", batchRF);
			const singleInfo = check("singleRF", singleRF);
			const atInfo = check("atRF", atRF);
			const quietInfo = check("quietJob", quietJob);
			const loudInfo = check("loudJob", loudJob);

			if (JSON.stringify(singleInfo.keys) !== JSON.stringify(batchInfo.keys)) {
				throw new Error("singleRF keys != batchRF keys: " + JSON.stringify(singleInfo.keys) + " vs " + JSON.stringify(batchInfo.keys));
			}
			if (JSON.stringify(atInfo.keys) !== JSON.stringify(batchInfo.keys)) {
				throw new Error("atRF keys != batchRF keys: " + JSON.stringify(atInfo.keys) + " vs " + JSON.stringify(batchInfo.keys));
			}
			if (JSON.stringify(quietInfo.keys) !== '["id","cmd","running","code","elapsedMs","bytes"]') {
				throw new Error("unexpected quietJob keys: " + JSON.stringify(quietInfo.keys));
			}
			if (JSON.stringify(loudInfo.keys) !== '["id","cmd","running","code","elapsedMs","bytes","tail"]') {
				throw new Error("unexpected loudJob keys: " + JSON.stringify(loudInfo.keys));
			}

			// Property assignment and delete succeed on all three APIs.
			singleRF.customTag = "SET_SINGLE";
			delete singleRF.text;
			atRF.customTag = "SET_AT";
			delete atRF.endLine;
			quietJob.customTag = "SET_JOB";
			delete quietJob.bytes;

			({
				singleMut: JSON.parse(JSON.stringify(singleRF)),
				atMut: JSON.parse(JSON.stringify(atRF)),
				jobMut: JSON.parse(JSON.stringify(quietJob)),
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("lazy views regression test failed: %s", res.Error)
	}
	m, ok := res.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T (%#v)", res.Result, res.Result)
	}
	singleMut := m["singleMut"].(map[string]any)
	if singleMut["customTag"] != "SET_SINGLE" {
		t.Fatalf("expected singleRF.customTag=SET_SINGLE, got %#v", singleMut)
	}
	if _, exists := singleMut["text"]; exists {
		t.Fatalf("expected deleted singleRF.text to be omitted, got %#v", singleMut)
	}
	atMut := m["atMut"].(map[string]any)
	if atMut["customTag"] != "SET_AT" {
		t.Fatalf("expected atRF.customTag=SET_AT, got %#v", atMut)
	}
	if _, exists := atMut["endLine"]; exists {
		t.Fatalf("expected deleted atRF.endLine to be omitted, got %#v", atMut)
	}
	jobMut := m["jobMut"].(map[string]any)
	if jobMut["customTag"] != "SET_JOB" {
		t.Fatalf("expected quietJob.customTag=SET_JOB, got %#v", jobMut)
	}
	if _, exists := jobMut["bytes"]; exists {
		t.Fatalf("expected deleted quietJob.bytes to be omitted, got %#v", jobMut)
	}

	// 2. Unmutated return values preserve O(1) typed Go struct unwrapping via normalizeExportedResult.
	unmutSingle := runCodeExec(ExecRequest{Cwd: dir, Code: `fs.readFn("a.go", "Alpha")`})
	if unmutSingle.Error != "" {
		t.Fatalf("unmutated single readFn error: %s", unmutSingle.Error)
	}
	if rf, ok := unmutSingle.Result.(readFnResult); !ok || !rf.Found || rf.Symbol != "Alpha" {
		t.Fatalf("expected unmutated single fs.readFn to unwrap to readFnResult, got %T (%#v)", unmutSingle.Result, unmutSingle.Result)
	}

	unmutAt := runCodeExec(ExecRequest{Cwd: dir, Code: `fs.readFnAt("a.go", 4)`})
	if unmutAt.Error != "" {
		t.Fatalf("unmutated readFnAt error: %s", unmutAt.Error)
	}
	if rf, ok := unmutAt.Result.(readFnResult); !ok || !rf.Found || rf.Symbol != "Alpha" {
		t.Fatalf("expected unmutated fs.readFnAt to unwrap to readFnResult, got %T (%#v)", unmutAt.Result, unmutAt.Result)
	}

	unmutJobs := runCodeExec(ExecRequest{Cwd: dir, Code: `sh.jobs()`})
	if unmutJobs.Error != "" {
		t.Fatalf("unmutated sh.jobs error: %s", unmutJobs.Error)
	}
	if _, ok := unmutJobs.Result.([]JobSummary); !ok {
		t.Fatalf("expected unmutated sh.jobs() to unwrap to []JobSummary, got %T (%#v)", unmutJobs.Result, unmutJobs.Result)
	}

	// 3. Mutated return values unwrap to map[string]any.
	mutSingle := runCodeExec(ExecRequest{Cwd: dir, Code: `const r = fs.readFn("a.go", "Alpha"); r.tag = "mut"; r;`})
	if mutSingle.Error != "" {
		t.Fatalf("mutated single readFn error: %s", mutSingle.Error)
	}
	if rm, ok := mutSingle.Result.(map[string]any); !ok || rm["tag"] != "mut" {
		t.Fatalf("expected mutated single fs.readFn to unwrap to map[string]any, got %T (%#v)", mutSingle.Result, mutSingle.Result)
	}
}
