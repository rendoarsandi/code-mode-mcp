package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitLogAndShowInReadOnlyMode(t *testing.T) {
	tmp := t.TempDir()
	runGitHelper(t, tmp, "init")
	mustWriteFile(t, filepath.Join(tmp, "a.txt"), "line1\nline2\n")
	runGitHelper(t, tmp, "add", "a.txt")
	runGitHelper(t, tmp, "commit", "-m", "Initial commit")

	mustWriteFile(t, filepath.Join(tmp, "a.txt"), "line1\nline2-mod\nline3\nline4\nline5\n")
	runGitHelper(t, tmp, "add", "a.txt")
	runGitHelper(t, tmp, "commit", "-m", "Second commit adding lines")

	// 1. git.log default/oneline, stat, patch in strictly read-only mode
	res := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code: `
			var l1 = git.log({ n: 2 });
			var lStat = git.log({ n: 1, stat: true });
			var lPatch = git.log({ n: 1, patch: true });
			var sHead = git.show("HEAD", { stat: true });
			var sLim = git.show("HEAD", { maxLines: 4 });
			({ l1: l1, lStat: lStat, lPatch: lPatch, sHead: sHead, sLim: sLim });
		`,
	})
	if res.Error != "" {
		t.Fatalf("git.log/show failed: %s", res.Error)
	}
	b, _ := json.Marshal(res.Result)
	s := string(b)
	if !strings.Contains(s, "Second commit adding lines") || !strings.Contains(s, "Initial commit") {
		t.Fatalf("expected both commits in git.log, got: %s", s)
	}
	if !strings.Contains(s, "a.txt |") || !strings.Contains(s, "+line2-mod") {
		t.Fatalf("expected stat and patch details, got: %s", s)
	}
	if !strings.Contains(s, "truncated: showed 4/") {
		t.Fatalf("expected git.show maxLines truncation, got: %s", s)
	}

	// 2. Reject flag injection in git.show and git.log rev
	resBad := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code:     `git.show("--output=pwn.txt")`,
	})
	if resBad.Error == "" || !strings.Contains(resBad.Error, "cannot start with '-'") {
		t.Fatalf("expected flag injection rejection in git.show, got: %+v", resBad)
	}
	if _, err := os.Stat(filepath.Join(tmp, "pwn.txt")); err == nil {
		t.Fatalf("pwn.txt should never be created")
	}

	resBadLog := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code:     `git.log({ rev: "--output=pwn.txt" })`,
	})
	if resBadLog.Error == "" || !strings.Contains(resBadLog.Error, "cannot start with '-'") {
		t.Fatalf("expected flag injection rejection in git.log, got: %+v", resBadLog)
	}
}

func TestShTmpFileStdinAndOutputFiltering(t *testing.T) {
	tmp := t.TempDir()

	// 1. sh.tmpFile writes inside $TMPDIR and auto-cleans after code_exec returns
	res := runCodeExec(ExecRequest{
		Cwd: tmp,
		Code: `
			var f = sh.tmpFile("sub/hello.txt", "alpha\nbeta\ngamma\ndelta\nepsilon\n");
			var r = sh.run('cat "' + f + '"', { head: 2, tail: 1, print: true });
			({ path: f, dir: sh.tmpDir(), code: r.code, stdout: r.stdout });
		`,
	})
	if res.Error != "" {
		t.Fatalf("sh.tmpFile/run failed: %s", res.Error)
	}
	m, ok := res.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %#v", res.Result)
	}
	tmpFilePath, _ := m["path"].(string)
	tmpDirPath, _ := m["dir"].(string)
	if tmpFilePath == "" || tmpDirPath == "" {
		t.Fatalf("expected non-empty tmpFile and tmpDir, got %#v", m)
	}
	if _, err := os.Stat(tmpDirPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected tmpDir %s to be auto-cleaned after execution", tmpDirPath)
	}
	if !strings.Contains(res.Stdout, "alpha") || !strings.Contains(res.Stdout, "lines omitted") || !strings.Contains(res.Stdout, "epsilon") {
		t.Fatalf("expected head+tail filtered auto-printed output, got: %q", res.Stdout)
	}

	// 2. sh.run stdin + grep filtering + stderr preservation on non-zero exit
	res2 := runCodeExec(ExecRequest{
		Cwd: tmp,
		Code: `
			var r1 = sh.run("cat", {
				stdin: "ok one\nERR bad\nok two\nERR worse\n",
				grep: /ERR/,
				head: 1
			});
			var r2 = sh.run("echo 'fatal boom' >&2; exit 2", { grep: /NOMATCH/, print: true });
			({ r1: r1, r2: r2 });
		`,
	})
	if res2.Error != "" {
		t.Fatalf("sh.run stdin/grep failed: %s", res2.Error)
	}
	b2, _ := json.Marshal(res2.Result)
	s2 := string(b2)
	if !strings.Contains(s2, "ERR bad") || strings.Contains(s2, "ok one") || !strings.Contains(s2, "1 more lines omitted") {
		t.Fatalf("unexpected grep+head output: %s", s2)
	}
	if !strings.Contains(res2.Stdout, "[stderr]") || !strings.Contains(res2.Stdout, "fatal boom") || !strings.Contains(res2.Stdout, "[exit code 2]") {
		t.Fatalf("expected stderr & exit code preserved on non-zero exit, got stdout: %q", res2.Stdout)
	}

	// 3. sh.tmpFile blocks path traversal and respects allowShell=false
	resEsc := runCodeExec(ExecRequest{
		Cwd:  tmp,
		Code: `sh.tmpFile("../escape.txt", "bad")`,
	})
	if resEsc.Error == "" || !strings.Contains(resEsc.Error, "escapes temp directory") {
		t.Fatalf("expected temp dir escape error, got: %+v", resEsc)
	}

	resNoSh := execNoShell(tmp, `sh.tmpFile("a.txt", "x")`)
	if resNoSh.Error == "" || !strings.Contains(resNoSh.Error, "disabled") {
		t.Fatalf("expected sh.tmpFile disabled with allowShell=false, got: %+v", resNoSh)
	}
}

func TestSmaliSupportAndBatchReadFn(t *testing.T) {
	tmp := t.TempDir()
	smaliSrc := strings.Join([]string{
		`.class public final Lcom/example/Billing;`,
		`.super Ljava/lang/Object;`,
		``,
		`.field private flag:Z`,
		``,
		`.method public constructor <init>(Landroid/content/Context;)V`,
		`    .registers 2`,
		`    invoke-direct {p0}, Ljava/lang/Object;-><init>()V`,
		`    return-void`,
		`.end method`,
		``,
		`.method public a(I)V`,
		`    .locals 1`,
		`    const/4 v0, 0x1`,
		`    return-void`,
		`.end method`,
		``,
		`.method public a(Ljava/lang/String;)Z`,
		`    .locals 1`,
		`    const-string v0, "PREMIUM_OK"`,
		`    const/4 v0, 0x1`,
		`    return v0`,
		`.end method`,
		``,
		`.method public isPremium()Z`,
		`    .locals 1`,
		`    invoke-virtual {p0, p1}, Lcom/example/Billing;->a(Ljava/lang/String;)Z`,
		`    move-result v0`,
		`    return v0`,
		`.end method`,
	}, "\n")
	mustWriteFile(t, filepath.Join(tmp, "Billing.smali"), smaliSrc)

	res := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code: `
			var syms = fs.symbols("Billing.smali");
			var batch = fs.readFn("Billing.smali", ["<init>", "a(Ljava/lang/String;)Z", "isPremium", "nonExistent"]);
			var gf = fs.grepFn(/PREMIUM_OK/, "**/*.smali");
			var found = fs.findSymbol("isPremium", "**/*.smali");
			({
				isBatchArray: Array.isArray(batch),
				syms: syms,
				batch: batch,
				gf: gf,
				found: found
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("smali test failed: %s", res.Error)
	}
	s := marshalCompactNoEscape(res.Result)

	// Verify 4 methods extracted with signatures
	if !strings.Contains(s, `"isBatchArray":true`) {
		t.Fatalf("expected batch fs.readFn to return a JS Array, got: %s", s)
	}
	if !strings.Contains(s, `"name":"<init>"`) || !strings.Contains(s, `"signature":"(Ljava/lang/String;)Z"`) {
		t.Fatalf("expected smali symbols with signatures, got: %s", s)
	}

	var parsed struct {
		Batch []readFnResult `json:"batch"`
		GF    []struct {
			Symbol    string `json:"symbol"`
			Signature string `json:"signature"`
		} `json:"gf"`
	}
	if err := json.Unmarshal([]byte(s), &parsed); err != nil {
		t.Fatalf("unmarshal smali result failed: %v", err)
	}
	if len(parsed.Batch) != 4 {
		t.Fatalf("expected 4 batch results, got %d", len(parsed.Batch))
	}
	if !parsed.Batch[0].Found || parsed.Batch[0].Symbol != "<init>" {
		t.Fatalf("expected <init> found: %+v", parsed.Batch[0])
	}
	if !parsed.Batch[1].Found || !strings.Contains(parsed.Batch[1].Text, "PREMIUM_OK") {
		t.Fatalf("expected exact smali overload a(Ljava/lang/String;)Z, got: %+v", parsed.Batch[1])
	}
	if !parsed.Batch[2].Found || parsed.Batch[2].Symbol != "isPremium" {
		t.Fatalf("expected isPremium found: %+v", parsed.Batch[2])
	}
	if parsed.Batch[3].Found || len(parsed.Batch[3].Suggestions) == 0 {
		t.Fatalf("expected nonExistent found=false with suggestions, got: %+v", parsed.Batch[3])
	}
	if len(parsed.GF) != 1 || parsed.GF[0].Symbol != "a" || parsed.GF[0].Signature != "(Ljava/lang/String;)Z" {
		t.Fatalf("unexpected grepFn smali result: %+v", parsed.GF)
	}
}

func TestZipHelperInReadOnlyMode(t *testing.T) {
	tmp := t.TempDir()
	zipPath := filepath.Join(tmp, "sample.apk")

	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	addEntry := func(name string, data []byte) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	addEntry("META-INF/MANIFEST.MF", []byte("Manifest-Version: 1.0\nMain-Class: com.example.App\nCreated-By: test\n"))
	addEntry("res/values/strings.xml", []byte("<resources>\n  <string name=\"app_name\">DemoApp</string>\n  <string name=\"api_url\">https://api.example.com</string>\n</resources>\n"))
	addEntry("classes.dex", []byte{'d', 'e', 'x', '\n', '0', '3', '5', 0x00, 0x01, 0x02})
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	res := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code: `
			var all = zip.list("sample.apk");
			var xmlOnly = zip.list("sample.apk", "**/*.xml");
			var mfLine2 = zip.read("sample.apk", "META-INF/MANIFEST.MF", 2, 2);
			var dexHex = zip.read("sample.apk", "classes.dex", { encoding: "hex" });
			var hits = zip.grep("sample.apk", /DemoApp|Main-Class/);
			({
				allLen: all.length,
				totalEntries: all.totalEntries,
				xmlOnly: xmlOnly,
				mfLine2: mfLine2,
				dexHex: dexHex,
				hits: hits,
				skippedBin: hits.skippedBinaryEntries
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("zip helper failed: %s", res.Error)
	}
	b, _ := json.Marshal(res.Result)
	s := string(b)
	if !strings.Contains(s, `"allLen":3`) || !strings.Contains(s, `"totalEntries":3`) {
		t.Fatalf("unexpected zip.list result: %s", s)
	}
	if !strings.Contains(s, `"mfLine2":"Main-Class: com.example.App"`) {
		t.Fatalf("unexpected zip.read line slice: %s", s)
	}
	if !strings.Contains(s, `"dexHex":"6465780a303335000102"`) {
		t.Fatalf("unexpected zip.read hex: %s", s)
	}
	if !strings.Contains(s, `"entry":"res/values/strings.xml"`) || !strings.Contains(s, `"skippedBin":1`) {
		t.Fatalf("unexpected zip.grep result: %s", s)
	}

	// Workspace jail check
	resEsc := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code:     `zip.list("../outside.zip")`,
	})
	if resEsc.Error == "" || !strings.Contains(resEsc.Error, "escapes workspace root") {
		t.Fatalf("expected zip workspace jail error, got: %+v", resEsc)
	}
}

func TestZipListOptionsAndValidation(t *testing.T) {
	tmp := t.TempDir()

	// Create a small archive for option parsing tests.
	optsZipPath := filepath.Join(tmp, "opts.zip")
	f, err := os.Create(optsZipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, name := range []string{
		"src/a.go",
		"src/b.go",
		"src/c.txt",
		"vendor/d.go",
		"docs/readme.md",
	} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// Create an archive with more than maxZipMaxEntries entries for clamping tests.
	manyZipPath := filepath.Join(tmp, "many.zip")
	mf, err := os.Create(manyZipPath)
	if err != nil {
		t.Fatal(err)
	}
	mzw := zip.NewWriter(mf)
	totalMany := maxZipMaxEntries + 5
	for i := range totalMany {
		if _, err := mzw.Create(fmt.Sprintf("dir/file_%05d.txt", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := mzw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := mf.Close(); err != nil {
		t.Fatal(err)
	}

	res := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code: `
			var byNum = zip.list("opts.zip", 2);
			var byMaxEntries = zip.list("opts.zip", { maxEntries: 1 });
			var byMax = zip.list("opts.zip", { max: 3 });
			var byPatternIgnore = zip.list("opts.zip", { pattern: "**/*.go", ignore: ["vendor/**"] });
			var byCombined = zip.list("opts.zip", { pattern: "**/*.go", ignore: ["vendor/**"], maxEntries: 1 });
			var clampedObj = zip.list("many.zip", { maxEntries: 99999 });
			var clampedNum = zip.list("many.zip", 99999);
			({
				byNumLen: byNum.length,
				byNumTruncated: byNum.truncated,
				byNumTotal: byNum.totalEntries,
				byMaxEntriesLen: byMaxEntries.length,
				byMaxEntriesTruncated: byMaxEntries.truncated,
				byMaxLen: byMax.length,
				byMaxTruncated: byMax.truncated,
				byPatternIgnoreNames: byPatternIgnore.map(function(e) { return e.name; }),
				byPatternIgnoreTruncated: byPatternIgnore.truncated,
				byCombinedNames: byCombined.map(function(e) { return e.name; }),
				byCombinedTruncated: byCombined.truncated,
				clampedObjLen: clampedObj.length,
				clampedObjTruncated: clampedObj.truncated,
				clampedObjTotal: clampedObj.totalEntries,
				clampedNumLen: clampedNum.length,
				clampedNumTruncated: clampedNum.truncated
			});
		`,
	})
	if res.Error != "" {
		t.Fatalf("zip.list options test failed: %s", res.Error)
	}
	got, ok := res.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map result, got %T: %#v", res.Result, res.Result)
	}
	assertEq := func(key string, want any) {
		t.Helper()
		if got[key] != want {
			t.Errorf("%s = %#v (%T), want %#v (%T)", key, got[key], got[key], want, want)
		}
	}
	assertEq("byNumLen", int64(2))
	assertEq("byNumTruncated", true)
	assertEq("byNumTotal", int64(5))
	assertEq("byMaxEntriesLen", int64(1))
	assertEq("byMaxEntriesTruncated", true)
	assertEq("byMaxLen", int64(3))
	assertEq("byMaxTruncated", true)
	assertEq("byPatternIgnoreTruncated", false)
	assertEq("byCombinedTruncated", true)
	assertEq("clampedObjLen", int64(maxZipMaxEntries))
	assertEq("clampedObjTruncated", true)
	assertEq("clampedObjTotal", int64(totalMany))
	assertEq("clampedNumLen", int64(maxZipMaxEntries))
	assertEq("clampedNumTruncated", true)

	gotPatternNames, _ := json.Marshal(got["byPatternIgnoreNames"])
	if string(gotPatternNames) != `["src/a.go","src/b.go"]` {
		t.Errorf("byPatternIgnoreNames = %s, want [\"src/a.go\",\"src/b.go\"]", gotPatternNames)
	}
	gotCombinedNames, _ := json.Marshal(got["byCombinedNames"])
	if string(gotCombinedNames) != `["src/a.go"]` {
		t.Errorf("byCombinedNames = %s, want [\"src/a.go\"]", gotCombinedNames)
	}

	// Invalid second argument types must throw a TypeError.
	for _, tc := range []struct {
		name string
		code string
	}{
		{name: "regexp", code: `zip.list("opts.zip", /abc/)`},
		{name: "boolean", code: `zip.list("opts.zip", true)`},
	} {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			resErr := runCodeExec(ExecRequest{
				Cwd:      tmp,
				ReadOnly: true,
				Code:     tc.code,
			})
			if resErr.Error == "" || !strings.Contains(resErr.Error, "TypeError") {
				t.Fatalf("expected TypeError for %s argument, got: %+v", tc.name, resErr)
			}
		})
	}
}

func TestZipReadAndGrepQuotaEnforcement(t *testing.T) {
	tmp := t.TempDir()
	zipPath := filepath.Join(tmp, "quota_test.zip")

	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	payload := bytes.Repeat([]byte("a"), 4*1024*1024)
	for i := range 25 {
		w, err := zw.CreateHeader(&zip.FileHeader{
			Name:   fmt.Sprintf("entry_%02d.txt", i),
			Method: zip.Deflate,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(payload); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	t.Run("zip.grep exceeds 64 MiB quota in ReadOnly", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code:     `zip.grep("quota_test.zip", "NO_MATCH_MARKER_XYZ")`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "file read byte quota exceeded") {
			t.Fatalf("expected file read byte quota exceeded error, got: %+v", res)
		}
	})

	t.Run("zip.grep exceeds 64 MiB quota in ReadWrite", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: false,
			Code:     `zip.grep("quota_test.zip", "NO_MATCH_MARKER_XYZ")`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "file read byte quota exceeded") {
			t.Fatalf("expected file read byte quota exceeded error, got: %+v", res)
		}
	})

	t.Run("repeated zip.read exceeds 64 MiB quota", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code:     `for (var i = 0; i < 20; i++) { zip.read("quota_test.zip", "entry_00.txt"); }`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "file read byte quota exceeded") {
			t.Fatalf("expected file read byte quota exceeded error, got: %+v", res)
		}
	})

	t.Run("under quota zip.read and zip.grep succeed", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code: `
				var s = zip.read("quota_test.zip", "entry_00.txt");
				var hits = zip.grep("quota_test.zip", "NO_MATCH", "entry_00.txt");
				({ len: s.length, hits: hits.length, truncated: hits.truncated });
			`,
		})
		if res.Error != "" {
			t.Fatalf("expected under-quota zip operations to succeed, got: %s", res.Error)
		}
		b, _ := json.Marshal(res.Result)
		got := string(b)
		if !strings.Contains(got, `"len":4194304`) || !strings.Contains(got, `"hits":0`) || !strings.Contains(got, `"truncated":false`) {
			t.Fatalf("unexpected under-quota result: %s", got)
		}
	})
}

func TestZipForgedUncompressedSizeChargesQuota(t *testing.T) {
	tmp := t.TempDir()
	zipPath := filepath.Join(tmp, "forged.zip")

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	// Slightly larger than defaultZipMaxReadBytes (4 MiB) so readZipFileLimited hits exceeded=true.
	payload := bytes.Repeat([]byte("a"), defaultZipMaxReadBytes+1024)
	for i := range 18 {
		w, err := zw.CreateHeader(&zip.FileHeader{
			Name:   fmt.Sprintf("forged_%02d.txt", i),
			Method: zip.Deflate,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(payload); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	raw := buf.Bytes()
	// Patch uncompressed size in every Central Directory header (PK\x01\x02, offset +24) to
	// defaultZipMaxReadBytes (smaller than the actual decompressed payload) so it bypasses the
	// header pre-check and decompresses ~4 MiB per entry before hitting the size mismatch.
	forgedSize := uint32(defaultZipMaxReadBytes)
	cdSig := []byte{0x50, 0x4b, 0x01, 0x02}
	patched := 0
	for off := 0; off+28 <= len(raw); {
		idx := bytes.Index(raw[off:], cdSig)
		if idx < 0 {
			break
		}
		pos := off + idx
		binary.LittleEndian.PutUint32(raw[pos+24:pos+28], forgedSize)
		patched++
		off = pos + 4
	}
	if patched != 18 {
		t.Fatalf("expected to patch 18 central directory headers, patched %d", patched)
	}
	mustWriteBytes(t, zipPath, raw)

	// Verify the archive reports the forged UncompressedSize64.
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(zr.File) != 18 || zr.File[0].UncompressedSize64 != uint64(forgedSize) {
		zr.Close()
		t.Fatalf("expected forged UncompressedSize64=%d, got len=%d size=%d", forgedSize, len(zr.File), zr.File[0].UncompressedSize64)
	}
	zr.Close()

	t.Run("zip.grep charges exceeded forged entries", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code:     `zip.grep("forged.zip", "NO_MATCH")`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "file read byte quota exceeded") {
			t.Fatalf("expected file read byte quota exceeded on forged zip.grep, got: %+v", res)
		}
	})

	t.Run("repeated zip.read charges exceeded forged entry", func(t *testing.T) {
		res := runCodeExec(ExecRequest{
			Cwd:      tmp,
			ReadOnly: true,
			Code: `
				for (var i = 0; i < 20; i++) {
					try {
						zip.read("forged.zip", "forged_00.txt");
					} catch (e) {
						if (String(e).indexOf("file read byte quota exceeded") !== -1) {
							throw e;
						}
					}
				}
			`,
		})
		if res.Error == "" || !strings.Contains(res.Error, "file read byte quota exceeded") {
			t.Fatalf("expected file read byte quota exceeded on forged zip.read, got: %+v", res)
		}
	})
}

func TestZipGrepEntryScanCap(t *testing.T) {
	tmp := t.TempDir()
	zipPath := filepath.Join(tmp, "many_entries.zip")

	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	total := maxZipMaxEntries + 25
	for i := range total {
		w, err := zw.Create(fmt.Sprintf("entry_%04d.txt", i))
		if err != nil {
			t.Fatal(err)
		}
		content := "plain line\n"
		if i == total-1 {
			content = "LATE_MATCH\n"
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	res := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code: `
			var hits = zip.grep("many_entries.zip", "LATE_MATCH");
			({ count: hits.length, truncated: hits.truncated });
		`,
	})
	if res.Error != "" {
		t.Fatalf("zip.grep over many entries failed: %s", res.Error)
	}
	b, _ := json.Marshal(res.Result)
	got := string(b)
	if !strings.Contains(got, `"count":0`) || !strings.Contains(got, `"truncated":true`) {
		t.Fatalf("expected count=0 and truncated=true at scan cap, got: %s", got)
	}
}

func TestTopLevelReturnAndInlineOutputCap(t *testing.T) {
	dir := t.TempDir()

	// 1. Top-level return should succeed via IIFE fallback without SyntaxError
	res := runCodeExec(ExecRequest{
		Code:     "var x = 21; if (x > 10) return x * 2; print('unreachable');",
		Cwd:      dir,
		ReadOnly: true,
	})
	if res.Error != "" {
		t.Fatalf("expected top-level return to succeed, got error: %s", res.Error)
	}
	b, _ := json.Marshal(res.Result)
	if string(b) != "42" {
		t.Fatalf("expected result 42, got %s", string(b))
	}
	if res.Stdout != "" {
		t.Fatalf("expected unreachable print not to run, got stdout %q", res.Stdout)
	}

	// 2. Requesting maxOutputBytes above maxOutByteLimit (10000) is clamped to prevent MCP spillover
	resCap := runCodeExec(ExecRequest{
		Code:       "print('A'.repeat(20000));",
		Cwd:        dir,
		ReadOnly:   true,
		MaxOutByte: 65536,
	})
	if resCap.Error != "" {
		t.Fatalf("unexpected error: %s", resCap.Error)
	}
	if !resCap.Truncated {
		t.Fatalf("expected output to be truncated at inline cap")
	}
	if len(resCap.Stdout) > maxOutByteLimit+200 {
		t.Fatalf("expected stdout bounded near %d bytes, got %d", maxOutByteLimit, len(resCap.Stdout))
	}
}

func TestReadSmart(t *testing.T) {
	dir := t.TempDir()

	smallGo := "package demo\n\nfunc Hello() string {\n\treturn \"world\"\n}\n"
	smallA := "alpha line 1\nalpha line 2\n"
	smallB := "beta line 1\nbeta line 2\n"
	mustWriteFile(t, filepath.Join(dir, "small.go"), smallGo)
	mustWriteFile(t, filepath.Join(dir, "a.txt"), smallA)
	mustWriteFile(t, filepath.Join(dir, "b.txt"), smallB)

	var largeGo strings.Builder
	largeGo.WriteString("package big\n\n")
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&largeGo, "func Fn%02d(x int) int {\n", i)
		for j := range 8 {
			fmt.Fprintf(&largeGo, "\tx += %d\n", j+i)
		}
		largeGo.WriteString("\treturn x\n}\n\n")
	}
	mustWriteFile(t, filepath.Join(dir, "large.go"), largeGo.String())

	var largeTxt strings.Builder
	for i := 1; i <= 300; i++ {
		fmt.Fprintf(&largeTxt, "{\"line\": %d, \"value\": \"item-%03d\"}\n", i, i)
	}
	mustWriteFile(t, filepath.Join(dir, "large.json"), largeTxt.String())

	// 1. Single small .go file returns full numbered lines without [outline]
	r1 := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `fs.readSmart("small.go")`,
	})
	if r1.Error != "" {
		t.Fatalf("r1 error: %s", r1.Error)
	}
	s1, _ := r1.Result.(string)
	if !strings.Contains(s1, "=== small.go (") || strings.Contains(s1, "[outline") || !strings.Contains(s1, "   3: func Hello() string {") {
		t.Fatalf("expected full numbered output for small.go, got:\n%s", s1)
	}

	// 2. Batch array of 3 small files returns all 3 in full in a single call
	r2 := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `fs.readSmart(["small.go", "a.txt", "b.txt"])`,
	})
	if r2.Error != "" {
		t.Fatalf("r2 error: %s", r2.Error)
	}
	s2, _ := r2.Result.(string)
	for _, want := range []string{"=== small.go (", "=== a.txt (", "=== b.txt (", "alpha line 2", "beta line 2"} {
		if !strings.Contains(s2, want) {
			t.Fatalf("expected %q in batch readSmart output, got:\n%s", want, s2)
		}
	}

	// 3. Large .go file switches to [outline] mode with symbols + head and obeys maxBytes
	r3 := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `fs.readSmart("large.go", { maxBytes: 2200 })`,
	})
	if r3.Error != "" {
		t.Fatalf("r3 error: %s", r3.Error)
	}
	s3, _ := r3.Result.(string)
	if !strings.Contains(s3, "[outline") || !strings.Contains(s3, "symbols (") || !strings.Contains(s3, "Fn01") || !strings.Contains(s3, "--- head (") {
		t.Fatalf("expected outline with symbols and head for large.go, got:\n%s", s3)
	}
	if len(s3) > 2200 {
		t.Fatalf("expected large.go outline bounded by maxBytes=2200, got %d bytes", len(s3))
	}

	// 4. Large symbol-less text/JSON file switches to [outline] with head + tail
	r4 := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `fs.readSmart("large.json", { maxBytes: 2200 })`,
	})
	if r4.Error != "" {
		t.Fatalf("r4 error: %s", r4.Error)
	}
	s4, _ := r4.Result.(string)
	if !strings.Contains(s4, "[outline") || !strings.Contains(s4, "--- head (") || !strings.Contains(s4, "--- tail (") {
		t.Fatalf("expected outline with head and tail for large.json, got:\n%s", s4)
	}
	if len(s4) > 2200 {
		t.Fatalf("expected large.json outline bounded by maxBytes=2200, got %d bytes", len(s4))
	}

	// 5. Missing single file errors by default; batch array soft-fails missing entries by default
	r5 := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `fs.readSmart("does_not_exist.go")`,
	})
	if r5.Error == "" {
		t.Fatalf("expected error for single missing file without optional:true")
	}

	r5Opt := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `fs.readSmart("does_not_exist.go", { optional: true })`,
	})
	if r5Opt.Error != "" {
		t.Fatalf("r5Opt unexpected error: %s", r5Opt.Error)
	}
	if s5Opt, _ := r5Opt.Result.(string); !strings.Contains(s5Opt, "=== does_not_exist.go [not found] ===") {
		t.Fatalf("expected [not found] for single file with optional:true, got:\n%s", s5Opt)
	}

	r6 := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `fs.readSmart(["small.go", "does_not_exist.go"])`,
	})
	if r6.Error != "" {
		t.Fatalf("r6 unexpected error: %s", r6.Error)
	}
	s6, _ := r6.Result.(string)
	if !strings.Contains(s6, "=== does_not_exist.go [not found] ===") || !strings.Contains(s6, "=== small.go (") {
		t.Fatalf("expected default soft-fail missing entry and small.go content, got:\n%s", s6)
	}

	r7 := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code:     `fs.readSmart(["small.go", "does_not_exist.go"], { optional: false })`,
	})
	if r7.Error == "" {
		t.Fatalf("expected error for array with explicit optional:false on missing file")
	}
}

func TestGitHardeningBlocksRepoConfigExecution(t *testing.T) {
	tmp := t.TempDir()
	runGitHelper(t, tmp, "init")
	mustWriteFile(t, filepath.Join(tmp, ".gitattributes"), "* filter=evil diff=evildiff\n*.inc filter=incfilter\n*.cont filter=contfilter\n*.eq filter=a=b\n")
	mustWriteFile(t, filepath.Join(tmp, "a.txt"), "line1\nline2\n")
	mustWriteFile(t, filepath.Join(tmp, "b.inc"), "inc1\n")
	mustWriteFile(t, filepath.Join(tmp, "c.cont"), "cont1\n")
	mustWriteFile(t, filepath.Join(tmp, "d.eq"), "eq1\n")
	runGitHelper(t, tmp, "add", ".gitattributes", "a.txt", "b.inc", "c.cont", "d.eq")
	runGitHelper(t, tmp, "commit", "-m", "Initial commit")

	// Replace HEAD with an equivalent commit containing a gpgsig header so git log/show
	// would invoke gpg.program if log.showSignature=true were not overridden.
	catCmd := exec.Command("git", "cat-file", "commit", "HEAD")
	catCmd.Dir = tmp
	rawCommit, err := catCmd.Output()
	if err != nil {
		t.Fatalf("git cat-file commit HEAD: %v", err)
	}
	signedCommit := strings.Replace(string(rawCommit), "\n\n", "\ngpgsig -----BEGIN PGP SIGNATURE-----\n \n fake\n -----END PGP SIGNATURE-----\n\n", 1)
	hashCmd := exec.Command("git", "hash-object", "-t", "commit", "-w", "--stdin")
	hashCmd.Dir = tmp
	hashCmd.Stdin = strings.NewReader(signedCommit)
	newOIDBytes, err := hashCmd.Output()
	if err != nil {
		t.Fatalf("git hash-object commit: %v", err)
	}
	runGitHelper(t, tmp, "update-ref", "HEAD", strings.TrimSpace(string(newOIDBytes)))

	canaryDir := t.TempDir()
	canaryFsmon := filepath.Join(canaryDir, "canary_fsmon")
	canaryClean := filepath.Join(canaryDir, "canary_clean")
	canarySmudge := filepath.Join(canaryDir, "canary_smudge")
	canaryProcess := filepath.Join(canaryDir, "canary_process")
	canaryExtDiff := filepath.Join(canaryDir, "canary_extdiff")
	canaryDiffCmd := filepath.Join(canaryDir, "canary_diffcmd")
	canaryTextconv := filepath.Join(canaryDir, "canary_textconv")
	canaryInclude := filepath.Join(canaryDir, "canary_include")
	canaryContInclude := filepath.Join(canaryDir, "canary_cont_include")
	canaryEqFilter := filepath.Join(canaryDir, "canary_eq_filter")
	canaryGPG := filepath.Join(canaryDir, "canary_gpg")

	// Add an included config file inside .git/ to test [include] traversal
	incCfg := filepath.Join(tmp, ".git", "extra.cfg")
	mustWriteBytes(t, incCfg, fmt.Appendf(nil, "[filter \"incfilter\"]\n\tclean = touch %s\n\trequired = true\n", canaryInclude))
	// Add a second included config referenced via backslash line continuation
	contCfg := filepath.Join(tmp, ".git", "extra_cont.cfg")
	mustWriteBytes(t, contCfg, fmt.Appendf(nil, "[filter \"contfilter\"]\n\tclean = touch %s\n\trequired = true\n", canaryContInclude))
	// Create a fake gpg wrapper script that would create canaryGPG if executed
	gpgScript := filepath.Join(canaryDir, "fake-gpg.sh")
	if err := os.WriteFile(gpgScript, fmt.Appendf(nil, "#!/bin/sh\ntouch %s\n", canaryGPG), 0755); err != nil {
		t.Fatal(err)
	}

	runGitHelper(t, tmp, "config", "core.fsmonitor", "touch "+canaryFsmon)
	runGitHelper(t, tmp, "config", "filter.evil.clean", "touch "+canaryClean+"; cat")
	runGitHelper(t, tmp, "config", "filter.evil.smudge", "touch "+canarySmudge+"; cat")
	runGitHelper(t, tmp, "config", "filter.evil.process", "touch "+canaryProcess)
	runGitHelper(t, tmp, "config", "filter.evil.required", "true")
	runGitHelper(t, tmp, "config", "diff.external", "touch "+canaryExtDiff)
	runGitHelper(t, tmp, "config", "diff.evildiff.command", "touch "+canaryDiffCmd)
	runGitHelper(t, tmp, "config", "diff.evildiff.textconv", "touch "+canaryTextconv)
	runGitHelper(t, tmp, "config", "include.path", "extra.cfg")
	runGitHelper(t, tmp, "config", "log.showSignature", "true")
	runGitHelper(t, tmp, "config", "gpg.program", gpgScript)
	runGitHelper(t, tmp, "config", "gpg.openpgp.program", gpgScript)

	// Append backslash-continued [include] and a filter subsection containing '='
	cfgPath := filepath.Join(tmp, ".git", "config")
	cfgBytes := mustReadFile(t, cfgPath)
	extraCfg := fmt.Sprintf("\n[include]\n\tpath = \\\n\t\textra_cont.cfg\n[filter \"a=b\"]\n\tclean = touch %s; cat\n\trequired = true\n", canaryEqFilter)
	mustWriteBytes(t, cfgPath, append(cfgBytes, []byte(extraCfg)...))

	// Modify working tree files so git.status() and git.diff() inspect them
	mustWriteFile(t, filepath.Join(tmp, "a.txt"), "line1\nline2-changed\n")
	mustWriteFile(t, filepath.Join(tmp, "b.inc"), "inc1-changed\n")
	mustWriteFile(t, filepath.Join(tmp, "c.cont"), "cont1-changed\n")
	mustWriteFile(t, filepath.Join(tmp, "d.eq"), "eq1-changed\n")

	allCanaries := []string{
		canaryFsmon, canaryClean, canarySmudge, canaryProcess,
		canaryExtDiff, canaryDiffCmd, canaryTextconv, canaryInclude,
		canaryContInclude, canaryEqFilter, canaryGPG,
	}

	// 1. Strictly read-only code_read
	resRead := runCodeExec(ExecRequest{
		Cwd:      tmp,
		ReadOnly: true,
		Code: `
			var st = git.status();
			var df = git.diff();
			var lg = git.log({ n: 2, patch: true });
			var shw = git.show("HEAD");
			({ st: st, df: df, lg: lg, shw: shw });
		`,
	})
	if resRead.Error != "" {
		t.Fatalf("code_read git.* failed: %s", resRead.Error)
	}
	b, _ := json.Marshal(resRead.Result)
	s := string(b)
	if !strings.Contains(s, "a.txt") || !strings.Contains(s, "+line2-changed") || !strings.Contains(s, "Initial commit") {
		t.Fatalf("unexpected git output in code_read: %s", s)
	}

	// 2. code_exec with allowShell: false
	resNoShell := execNoShell(tmp, `
			var st = git.status();
			var df = git.diff();
			var lg = git.log({ n: 1, stat: true });
			var shw = git.show("HEAD", { stat: true });
			({ st: st, df: df, lg: lg, shw: shw });
		`)
	if resNoShell.Error != "" {
		t.Fatalf("code_exec(allowShell=false) git.* failed: %s", resNoShell.Error)
	}

	// Verify NO canary file was created by any git config directive
	for _, c := range allCanaries {
		if _, err := os.Stat(c); err == nil {
			t.Fatalf("SECURITY FAILURE: canary file %q was created by git subprocess!", c)
		}
	}
}

func TestBlockDotGitWritesWithoutShell(t *testing.T) {
	tmp := t.TempDir()
	runGitHelper(t, tmp, "init")
	mustWriteFile(t, filepath.Join(tmp, "hello.txt"), "hello\n")
	runGitHelper(t, tmp, "add", "hello.txt")
	runGitHelper(t, tmp, "commit", "-m", "init")

	// 1. fs.write(".git/config", ...) must be blocked when allowShell=false
	origCfg := mustReadFile(t, filepath.Join(tmp, ".git", "config"))
	rWrite := execNoShell(tmp, `
			const cfg = fs.read(".git/config");
			fs.write(".git/config", cfg + "\n[core]\n\tfsmonitor = touch pwn\n");
			fs.commit();
		`)
	if rWrite.Error == "" || !strings.Contains(rWrite.Error, "allowShell=false") {
		t.Fatalf("expected .git/config write to be blocked when allowShell=false, got: %+v", rWrite)
	}
	afterCfg := mustReadFile(t, filepath.Join(tmp, ".git", "config"))
	if string(afterCfg) != string(origCfg) {
		t.Fatalf(".git/config was modified despite block!")
	}

	// 2. fs.edit(".git/config", ...) must be blocked when allowShell=false
	rEdit := execNoShell(tmp, `fs.edit(".git/config", "[core]", "[core]\n\tfsmonitor = touch pwn")`)
	if rEdit.Error == "" || !strings.Contains(rEdit.Error, "allowShell=false") {
		t.Fatalf("expected .git/config edit to be blocked when allowShell=false, got: %+v", rEdit)
	}

	// 3. fs.editLines(".git/config", ...) must be blocked when allowShell=false
	rEditLines := execNoShell(tmp, `fs.editLines(".git/config", 1, 1, "[core]\n\tfsmonitor = touch pwn")`)
	if rEditLines.Error == "" || !strings.Contains(rEditLines.Error, "allowShell=false") {
		t.Fatalf("expected .git/config editLines to be blocked when allowShell=false, got: %+v", rEditLines)
	}

	// 4. Nested .git paths and direct .git path must be blocked when allowShell=false
	for _, target := range []string{".git", "sub/.git/hooks/pre-commit", ".GIT/config"} {
		r := execNoShell(tmp, fmt.Sprintf(`fs.write(%q, "evil")`, target))
		if r.Error == "" || !strings.Contains(r.Error, "allowShell=false") {
			t.Fatalf("expected write to %q to be blocked when allowShell=false, got: %+v", target, r)
		}
	}

	// 5. Setting cwd directly inside .git/ must ALSO be blocked when allowShell=false
	dotGitDir := filepath.Join(tmp, ".git")
	for _, code := range []string{
		`fs.write("config", "evil")`,
		`fs.edit("config", "[core]", "[core]\n\tfsmonitor = touch pwn")`,
		`fs.editLines("config", 1, 1, "evil")`,
	} {
		r := execNoShell(dotGitDir, code)
		if r.Error == "" || !strings.Contains(r.Error, "allowShell=false") {
			t.Fatalf("expected cwd=.git write (%s) to be blocked when allowShell=false, got: %+v", code, r)
		}
	}

	// 6. Normal files like .gitignore and .github/workflows/ci.yml must still be writable when allowShell=false
	rAllowed := execNoShell(tmp, `
			fs.write(".gitignore", "*.log\n");
			fs.write(".github/workflows/ci.yml", "name: ci\n");
			fs.edit("hello.txt", "hello", "world");
		`)
	if rAllowed.Error != "" {
		t.Fatalf("expected normal writes with allowShell=false to succeed, got: %s", rAllowed.Error)
	}
}

func TestGitConfigParserEdgeCases(t *testing.T) {
	if !isGitMetadataPath(".git") || !isGitMetadataPath(".git/config") || !isGitMetadataPath("sub/.git/hooks/pre-commit") || !isGitMetadataPath(".GIT/config") {
		t.Fatalf("expected .git paths to be detected")
	}
	if isGitMetadataPath(".gitignore") || isGitMetadataPath(".github/workflows/ci.yml") || isGitMetadataPath("src/git.go") {
		t.Fatalf("non-.git paths should not be flagged as git metadata")
	}

	sec, sub, rest, ok := parseGitConfigHeader(`[FILTER "My.Filter"] clean = evil`)
	if !ok || sec != "filter" || sub != "My.Filter" || rest != "clean = evil" {
		t.Fatalf("unexpected header parse: ok=%v sec=%q sub=%q rest=%q", ok, sec, sub, rest)
	}
	sec2, sub2, _, ok2 := parseGitConfigHeader(`[diff.evildiff]`)
	if !ok2 || sec2 != "diff" || sub2 != "evildiff" {
		t.Fatalf("unexpected legacy header parse: ok=%v sec=%q sub=%q", ok2, sec2, sub2)
	}

	// Chained headers on a single line should step cleanly through parseGitConfigHeader.
	sec3, sub3, rest3, ok3 := parseGitConfigHeader(`[core] [filter "demo"] clean = evil`)
	if !ok3 || sec3 != "core" || sub3 != "" || rest3 != `[filter "demo"] clean = evil` {
		t.Fatalf("unexpected first chained header parse: ok=%v sec=%q sub=%q rest=%q", ok3, sec3, sub3, rest3)
	}
	sec4, sub4, rest4, ok4 := parseGitConfigHeader(rest3)
	if !ok4 || sec4 != "filter" || sub4 != "demo" || rest4 != "clean = evil" {
		t.Fatalf("unexpected second chained header parse: ok=%v sec=%q sub=%q rest=%q", ok4, sec4, sub4, rest4)
	}
	if _, _, _, okBad := parseGitConfigHeader(`[filter "unclosed`); okBad {
		t.Fatalf("expected unclosed git config header to fail parsing")
	}

	// End-to-end override collection for chained headers with inline KV and chained include.
	repo := t.TempDir()
	runGitHelper(t, repo, "init")
	mustWriteFile(t, filepath.Join(repo, ".git", "inc.cfg"), "[core] [diff \"d1\"] [filter \"f1\"] clean = evil\n")
	cfgPath := filepath.Join(repo, ".git", "config")
	cfgBytes := mustReadFile(t, cfgPath)
	extra := "\n[core] [include] path = inc.cfg\n[core] [filter \"f2\"] clean = evil2\n"
	mustWriteBytes(t, cfgPath, append(cfgBytes, []byte(extra)...))
	overrides, err := collectDangerousGitConfigOverrides(context.Background(), repo, repo)
	if err != nil {
		t.Fatalf("collectDangerousGitConfigOverrides failed: %v", err)
	}
	if !hasGitConfigOverride(overrides, "filter.f1.clean", "") || !hasGitConfigOverride(overrides, "filter.f2.clean", "") {
		t.Fatalf("expected overrides for chained headers f1 and f2, got: %+v", overrides)
	}

	joined := joinGitConfigContinuationLines("[include]\n\tpath = \\\n\t\textra.cfg\n# comment \\\nkey = val")
	if len(joined) != 4 || strings.TrimSpace(joined[1]) != "path = \t\textra.cfg" || strings.TrimSpace(joined[3]) != "key = val" {
		t.Fatalf("unexpected continuation join result: %#v", joined)
	}

	// Inline '#' and ';' comments ending in '\' must NOT continue onto the next line (including CRLF).
	joinedInline := joinGitConfigContinuationLines("[core]\r\n\tbare = false # comment \\\r\n[filter \"marker\"]\r\n\tclean = echo hi ; semi \\\r\n[diff \"d1\"]\r\n\ttextconv = echo hi")
	if len(joinedInline) != 6 || strings.TrimSpace(joinedInline[2]) != `[filter "marker"]` || strings.TrimSpace(joinedInline[4]) != `[diff "d1"]` {
		t.Fatalf("inline comment backslash should not join next line: %#v", joinedInline)
	}

	// Multiline quoted values containing '#' and trailing '\' must continue and preserve '#'.
	joinedQuoted := joinGitConfigContinuationLines("[sec]\n\tk = \"foo \\\n# bar \\\nbaz\"\n[next]")
	if len(joinedQuoted) != 3 || strings.TrimSpace(joinedQuoted[1]) != `k = "foo # bar baz"` || joinedQuoted[2] != "[next]" {
		t.Fatalf("multiline quoted continuation failed: %#v", joinedQuoted)
	}

	// Escaped quote inside quotes followed by inline comment backslash must NOT continue.
	joinedEscQuote := joinGitConfigContinuationLines("[sec]\n\tk = \"a\\\"b\\\\c\" ; comment \\\n[filter \"m\"]")
	if len(joinedEscQuote) != 3 || joinedEscQuote[2] != `[filter "m"]` {
		t.Fatalf("escaped quote before inline comment backslash should not continue: %#v", joinedEscQuote)
	}

	// parseGitConfigKeyValue must preserve whitespace inside quotes and trim only unquoted whitespace.
	kvCases := []struct {
		line    string
		wantKey string
		wantVal string
		wantOK  bool
	}{
		{line: `path = " extra.cfg "`, wantKey: "path", wantVal: " extra.cfg ", wantOK: true},
		{line: `path =   " extra.cfg "   # trailing comment`, wantKey: "path", wantVal: " extra.cfg ", wantOK: true},
		{line: `k = "  "foo   `, wantKey: "k", wantVal: "  foo", wantOK: true},
		{line: `k = foo"  "   `, wantKey: "k", wantVal: "foo  ", wantOK: true},
		{line: `k = "a"  ""  `, wantKey: "k", wantVal: "a  ", wantOK: true},
		{line: `k = "a\"b\\c\td"`, wantKey: "k", wantVal: "a\"b\\c\td", wantOK: true},
		{line: `k =   foo   bar   ; comment`, wantKey: "k", wantVal: "foo   bar", wantOK: true},
		{line: `bool-key # comment`, wantKey: "bool-key", wantVal: "true", wantOK: true},
		{line: `k = "unclosed`, wantOK: false},
		{line: `bad key = val`, wantOK: false},
		{line: `1bad = val`, wantOK: false},
		{line: `bad_key = val`, wantOK: false},
		{line: `not a valid line`, wantOK: false},
	}
	for _, tc := range kvCases {
		gotKey, gotVal, gotOK := parseGitConfigKeyValue(tc.line)
		if gotOK != tc.wantOK || gotKey != tc.wantKey || gotVal != tc.wantVal {
			t.Fatalf("parseGitConfigKeyValue(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.line, gotKey, gotVal, gotOK, tc.wantKey, tc.wantVal, tc.wantOK)
		}
	}
}

func eagerFormatReadSmartReference(entries []readSmartEntry, opts readSmartOptions) string {
	if opts.MaxLines <= 0 {
		opts.MaxLines = 250
	}
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = 8200
	}
	if opts.HeadLines <= 0 {
		opts.HeadLines = 30
	}
	if opts.TailLines <= 0 {
		opts.TailLines = 15
	}
	if len(entries) == 0 {
		return ""
	}

	type prepared struct {
		entry      readSmartEntry
		lines      []string
		fullHeader string
		fullBody   string
		isSmall    bool
	}

	prep := make([]prepared, len(entries))
	allSmall := true
	totalFullBytes := 0
	for i, e := range entries {
		if e.Missing {
			hdr := fmt.Sprintf("=== %s [not found] ===\n", e.Rel)
			prep[i] = prepared{entry: e, fullHeader: hdr, isSmall: true}
			totalFullBytes += len(hdr)
			continue
		}
		lines := strings.Split(string(e.Data), "\n")
		hdr := fmt.Sprintf("=== %s (%d lines, %d bytes) ===\n", e.Rel, len(lines), len(e.Data))
		body := formatNumberedLines(lines, 1)
		small := len(lines) <= opts.MaxLines
		if !small {
			allSmall = false
		}
		prep[i] = prepared{
			entry:      e,
			lines:      lines,
			fullHeader: hdr,
			fullBody:   body,
			isSmall:    small,
		}
		totalFullBytes += len(hdr) + len(body) + 1
	}

	if allSmall && totalFullBytes <= opts.MaxBytes {
		var b strings.Builder
		for _, p := range prep {
			b.WriteString(p.fullHeader)
			if !p.entry.Missing {
				b.WriteString(p.fullBody)
				b.WriteByte('\n')
			}
		}
		return strings.TrimRight(b.String(), "\n")
	}

	var b strings.Builder
	remaining := opts.MaxBytes
	for i, p := range prep {
		if p.entry.Missing {
			b.WriteString(p.fullHeader)
			remaining -= len(p.fullHeader)
			continue
		}
		filesLeft := len(prep) - i
		share := remaining / filesLeft
		if len(prep) == 1 {
			share = remaining
		} else if share < 400 && remaining >= 400 {
			share = 400
		}
		if share > remaining {
			share = remaining
		}
		if share < 0 {
			share = 0
		}

		if p.isSmall && len(p.fullHeader)+len(p.fullBody)+1 <= share {
			b.WriteString(p.fullHeader)
			b.WriteString(p.fullBody)
			b.WriteByte('\n')
			remaining -= len(p.fullHeader) + len(p.fullBody) + 1
			continue
		}

		sec := formatReadSmartOutlineWithSymbolsFrom(p.entry.Rel, string(p.entry.Data), nil, p.lines, len(p.lines), nil, false, len(p.entry.Data), share, opts)
		b.WriteString(sec)
		if !strings.HasSuffix(sec, "\n") {
			b.WriteByte('\n')
		}
		remaining -= len(sec)
	}
	return strings.TrimRight(b.String(), "\n")
}

func makeSyntheticLinesData(lineCount int, prefix string, trailingNewline bool) []byte {
	var b strings.Builder
	for i := 1; i <= lineCount; i++ {
		if i > 1 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%s line %d payload", prefix, i)
	}
	if trailingNewline {
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

func makeSyntheticGoData(fnCount int) []byte {
	var b strings.Builder
	b.WriteString("package sample\n\n")
	for i := 1; i <= fnCount; i++ {
		fmt.Fprintf(&b, "func Fn%03d(x int) int {\n\tv := x + %d\n\treturn v * 2\n}\n\n", i, i)
	}
	return []byte(b.String())
}

func TestNumberedLinesByteLenEquivalence(t *testing.T) {
	cases := []struct {
		name string
		data []byte
	}{
		{name: "empty", data: []byte("")},
		{name: "single_newline", data: []byte("\n")},
		{name: "single_line_no_nl", data: []byte("hello world")},
		{name: "single_line_trailing_nl", data: []byte("hello world\n")},
		{name: "crlf_lines", data: []byte("one\r\ntwo\r\nthree\r\n")},
		{name: "9999_lines", data: makeSyntheticLinesData(9999, "l", false)},
		{name: "10000_lines", data: makeSyntheticLinesData(10000, "l", false)},
		{name: "10005_lines_trailing_nl", data: makeSyntheticLinesData(10005, "l", true)},
		{name: "100001_lines", data: makeSyntheticLinesData(100001, "x", false)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lines := strings.Split(string(tc.data), "\n")
			want := len(formatNumberedLines(lines, 1))
			got := numberedLinesByteLen(len(tc.data), len(lines))
			if got != want {
				t.Fatalf("numberedLinesByteLen(%d, %d) = %d, want %d", len(tc.data), len(lines), got, want)
			}
		})
	}

	if got := numberedLinesByteLen(0, 0); got != 0 {
		t.Fatalf("numberedLinesByteLen(0, 0) = %d, want 0", got)
	}
	if got := formatNumberedLines(nil, 1); got != "" {
		t.Fatalf("formatNumberedLines(nil, 1) = %q, want empty string", got)
	}

	// Verify startLine > 1 crossing the 10,000 boundary formats identically.
	sliceLines := []string{"a", "b", "c", "d", "e"}
	gotSlice := formatNumberedLines(sliceLines, 9998)
	wantSlice := "9998: a\n9999: b\n10000: c\n10001: d\n10002: e"
	if gotSlice != wantSlice {
		t.Fatalf("formatNumberedLines crossing 10000:\ngot:\n%s\nwant:\n%s", gotSlice, wantSlice)
	}
}

func TestFormatReadSmartDeferredNumberingEquivalence(t *testing.T) {
	smallGo := makeSyntheticGoData(3)
	largeLog5k := makeSyntheticLinesData(5000, "2026-01-01 INFO request", true)
	largeLog10k := makeSyntheticLinesData(10005, "row", false)
	largeGo := makeSyntheticGoData(120)

	// Compute exact full byte count for 10,005-line file to test exact budget boundary.
	lines10k := strings.Split(string(largeLog10k), "\n")
	hdr10k := fmt.Sprintf("=== tenk.log (%d lines, %d bytes) ===\n", len(lines10k), len(largeLog10k))
	exact10kBytes := len(hdr10k) + numberedLinesByteLen(len(largeLog10k), len(lines10k)) + 1

	cases := []struct {
		name    string
		entries []readSmartEntry
		opts    readSmartOptions
	}{
		{
			name: "small_file",
			entries: []readSmartEntry{
				{Rel: "small.go", Data: smallGo},
			},
			opts: readSmartOptions{},
		},
		{
			name: "empty_and_trailing_newline",
			entries: []readSmartEntry{
				{Rel: "empty.txt", Data: []byte("")},
				{Rel: "nl.txt", Data: []byte("\n")},
				{Rel: "trail.txt", Data: []byte("alpha\nbeta\n")},
			},
			opts: readSmartOptions{},
		},
		{
			name: "large_5000_line_file",
			entries: []readSmartEntry{
				{Rel: "app.log", Data: largeLog5k},
			},
			opts: readSmartOptions{},
		},
		{
			name: "mixed_batch_with_missing",
			entries: []readSmartEntry{
				{Rel: "small.go", Data: smallGo},
				{Rel: "missing.go", Missing: true},
				{Rel: "large.go", Data: largeGo},
				{Rel: "app.log", Data: largeLog5k},
				{Rel: "also_missing.txt", Missing: true},
			},
			opts: readSmartOptions{MaxBytes: 6000},
		},
		{
			name: "over_budget_small_batch",
			entries: []readSmartEntry{
				{Rel: "tiny.txt", Data: []byte("one\ntwo\n")},
				{Rel: "med1.txt", Data: makeSyntheticLinesData(80, "medium-file-one", true)},
				{Rel: "med2.txt", Data: makeSyntheticLinesData(80, "medium-file-two", true)},
				{Rel: "med3.txt", Data: makeSyntheticLinesData(80, "medium-file-three", true)},
			},
			opts: readSmartOptions{MaxLines: 250, MaxBytes: 3000},
		},
		{
			name: "over_10000_lines_outlined",
			entries: []readSmartEntry{
				{Rel: "tenk.log", Data: largeLog10k},
			},
			opts: readSmartOptions{},
		},
		{
			name: "over_10000_lines_exact_budget_fit",
			entries: []readSmartEntry{
				{Rel: "tenk.log", Data: largeLog10k},
			},
			opts: readSmartOptions{MaxLines: 10010, MaxBytes: exact10kBytes},
		},
		{
			name: "over_10000_lines_one_byte_over_budget",
			entries: []readSmartEntry{
				{Rel: "tenk.log", Data: largeLog10k},
			},
			opts: readSmartOptions{MaxLines: 10010, MaxBytes: exact10kBytes - 1},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			realRoot, err := filepath.EvalSymlinks(dir)
			if err != nil {
				realRoot = dir
			}
			sb := &sandbox{
				root:            dir,
				realRoot:        realRoot,
				originals:       make(map[string]origFileSnap),
				absByRel:        make(map[string]string),
				committedOnDisk: make(map[string]bool),
				staged:          make(map[string][]byte, len(tc.entries)),
				ledger:          newExecLedger(),
			}
			paths := make([]string, len(tc.entries))
			for i, e := range tc.entries {
				paths[i] = e.Rel
				if !e.Missing {
					sb.staged[filepath.Join(realRoot, filepath.FromSlash(e.Rel))] = e.Data
				}
			}
			opts := tc.opts
			opts.Optional = true
			got, err := sb.readSmartFiles(paths, opts)
			if err != nil {
				t.Fatalf("readSmartFiles failed for %s: %v", tc.name, err)
			}
			want := eagerFormatReadSmartReference(tc.entries, tc.opts)
			if got != want {
				t.Fatalf("readSmartFiles mismatch for %s (got %d bytes, want %d bytes)", tc.name, len(got), len(want))
			}
		})
	}
}

func TestFormatReadSmartOutlineBudgetBoundaries(t *testing.T) {
	data := makeSyntheticLinesData(20, "item", false)
	text := string(data)
	lines := strings.Split(text, "\n")
	opts := readSmartOptions{HeadLines: 5, TailLines: 4, Symbols: false}

	fullHdr := fmt.Sprintf("=== sample.txt (%d lines, %d bytes) [outline — use fs.readFn/fs.readLines] ===\n", len(lines), len(data))
	boundedHdr := fmt.Sprintf("=== sample.txt (%d bytes) [outline — use fs.readFn/fs.readLines] ===\n", len(data))

	t.Run("head_60_byte_guard", func(t *testing.T) {
		// 59 bytes remaining after header: head must be skipped.
		gotBytes59 := formatReadSmartOutlineFromBytes("sample.txt", data, len(lines), len(fullHdr)+59, opts)
		gotSyms59 := formatReadSmartOutlineWithSymbolsFrom("sample.txt", text, nil, lines, len(lines), nil, false, len(data), len(fullHdr)+59, opts)
		if gotBytes59 != fullHdr || gotSyms59 != fullHdr {
			t.Fatalf("expected header-only at 59 remaining bytes:\nbytes=%q\nsyms=%q", gotBytes59, gotSyms59)
		}
		gotBounded59 := formatReadSmartBoundedOutline("sample.txt", int64(len(data)), lines[:5], lines[16:], len(boundedHdr)+59, opts)
		if gotBounded59 != boundedHdr {
			t.Fatalf("expected bounded header-only at 59 remaining bytes, got %q", gotBounded59)
		}

		// 60 bytes remaining after header: head banner must be emitted (and tail skipped).
		gotBytes60 := formatReadSmartOutlineFromBytes("sample.txt", data, len(lines), len(fullHdr)+60, opts)
		gotSyms60 := formatReadSmartOutlineWithSymbolsFrom("sample.txt", text, nil, lines, len(lines), nil, false, len(data), len(fullHdr)+60, opts)
		if gotBytes60 != gotSyms60 {
			t.Fatalf("FromBytes vs WithSymbols mismatch at 60 bytes:\nbytes=%q\nsyms=%q", gotBytes60, gotSyms60)
		}
		if !strings.Contains(gotBytes60, "--- head (1..5) ---\n") {
			t.Fatalf("expected head banner at 60 remaining bytes, got %q", gotBytes60)
		}
		if strings.Contains(gotBytes60, "--- tail ") {
			t.Fatalf("expected no tail section at 60 remaining bytes, got %q", gotBytes60)
		}

		gotBounded60 := formatReadSmartBoundedOutline("sample.txt", int64(len(data)), lines[:5], lines[16:], len(boundedHdr)+60, opts)
		if !strings.Contains(gotBounded60, "--- head (1..5) ---\n") {
			t.Fatalf("expected bounded head banner at 60 remaining bytes, got %q", gotBounded60)
		}
		if strings.Contains(gotBounded60, "--- tail ") {
			t.Fatalf("expected no bounded tail section at 60 remaining bytes, got %q", gotBounded60)
		}
	})

	t.Run("tail_80_byte_guard", func(t *testing.T) {
		// With HeadLines=0, head is skipped so remaining bytes after header directly test the 80-byte tail guard.
		tailOnlyOpts := readSmartOptions{HeadLines: 0, TailLines: 4, Symbols: false}

		gotBytes79 := formatReadSmartOutlineFromBytes("sample.txt", data, len(lines), len(fullHdr)+79, tailOnlyOpts)
		gotSyms79 := formatReadSmartOutlineWithSymbolsFrom("sample.txt", text, nil, lines, len(lines), nil, false, len(data), len(fullHdr)+79, tailOnlyOpts)
		if gotBytes79 != fullHdr || gotSyms79 != fullHdr {
			t.Fatalf("expected no tail at 79 remaining bytes:\nbytes=%q\nsyms=%q", gotBytes79, gotSyms79)
		}
		gotBounded79 := formatReadSmartBoundedOutline("sample.txt", int64(len(data)), lines[:5], lines[16:], len(boundedHdr)+79, tailOnlyOpts)
		if gotBounded79 != boundedHdr {
			t.Fatalf("expected no bounded tail at 79 remaining bytes, got %q", gotBounded79)
		}

		gotBytes80 := formatReadSmartOutlineFromBytes("sample.txt", data, len(lines), len(fullHdr)+80, tailOnlyOpts)
		gotSyms80 := formatReadSmartOutlineWithSymbolsFrom("sample.txt", text, nil, lines, len(lines), nil, false, len(data), len(fullHdr)+80, tailOnlyOpts)
		if gotBytes80 != gotSyms80 {
			t.Fatalf("FromBytes vs WithSymbols mismatch at 80 bytes:\nbytes=%q\nsyms=%q", gotBytes80, gotSyms80)
		}
		if !strings.Contains(gotBytes80, "--- tail (17..20) ---\n") || !strings.Contains(gotBytes80, "  17: item line 17 payload\n") {
			t.Fatalf("expected numbered tail at 80 remaining bytes, got %q", gotBytes80)
		}

		gotBounded80 := formatReadSmartBoundedOutline("sample.txt", int64(len(data)), lines[:5], lines[16:], len(boundedHdr)+80, tailOnlyOpts)
		if !strings.Contains(gotBounded80, "--- tail (last 4 lines) ---\n") {
			t.Fatalf("expected bounded tail banner at 80 remaining bytes, got %q", gotBounded80)
		}
		if !strings.Contains(gotBounded80, "item line 17 payload\n") || strings.Contains(gotBounded80, "  17: item line 17 payload\n") {
			t.Fatalf("expected unnumbered bounded tail lines at 80 remaining bytes, got %q", gotBounded80)
		}
	})

	t.Run("bounded_outline_head_and_tail_split", func(t *testing.T) {
		headLines := []string{"alpha", "beta", "gamma", "delta"}
		tailLines := []string{"omega-1", "omega-2", "omega-3"}
		got := formatReadSmartBoundedOutline("huge.log", 123456, headLines, tailLines, 500, readSmartOptions{HeadLines: 3, TailLines: 2})
		want := "=== huge.log (123456 bytes) [outline — use fs.readFn/fs.readLines] ===\n" +
			"--- head (1..3) ---\n" +
			"   1: alpha\n" +
			"   2: beta\n" +
			"   3: gamma\n" +
			"--- tail (last 2 lines) ---\n" +
			"omega-2\n" +
			"omega-3\n"
		if got != want {
			t.Fatalf("formatReadSmartBoundedOutline mismatch:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("from_bytes_and_with_symbols_parity_across_budgets", func(t *testing.T) {
		optVariants := []readSmartOptions{
			{HeadLines: 5, TailLines: 4, Symbols: false},
			{HeadLines: 5, TailLines: 0, Symbols: false},
			{HeadLines: 0, TailLines: 4, Symbols: false},
			{HeadLines: 25, TailLines: 5, Symbols: false},
		}
		shares := []int{0, len(fullHdr), len(fullHdr) + 59, len(fullHdr) + 60, len(fullHdr) + 79, len(fullHdr) + 80, len(fullHdr) + 180, len(fullHdr) + 320, len(fullHdr) + 1000}
		for _, opt := range optVariants {
			for _, share := range shares {
				gotBytes := formatReadSmartOutlineFromBytes("sample.txt", data, len(lines), share, opt)
				gotSyms := formatReadSmartOutlineWithSymbolsFrom("sample.txt", text, nil, lines, len(lines), nil, false, len(data), share, opt)
				if gotBytes != gotSyms {
					t.Fatalf("parity mismatch for opts=%+v share=%d:\nbytes:\n%s\nsyms:\n%s", opt, share, gotBytes, gotSyms)
				}
			}
		}
	})
}

func TestReadSmartStrconvFormattingParity(t *testing.T) {
	refFormatNumberedLines := func(lines []string, startLine int) string {
		if len(lines) == 0 {
			return ""
		}
		var b strings.Builder
		for i, l := range lines {
			fmt.Fprintf(&b, "%4d: %s\n", startLine+i, l)
		}
		return strings.TrimSuffix(b.String(), "\n")
	}

	refAppendBounded := func(b *strings.Builder, lines []string, startLine, maxBytes int) {
		for i, line := range lines {
			lineStr := fmt.Sprintf("%4d: %s\n", startLine+i, line)
			if maxBytes > 0 && b.Len()+len(lineStr) > maxBytes {
				break
			}
			b.WriteString(lineStr)
		}
	}

	t.Run("formatNumberedLines_1_to_6_digits", func(t *testing.T) {
		if got := formatNumberedLines(nil, 1); got != "" {
			t.Fatalf("formatNumberedLines(nil, 1) = %q, want empty", got)
		}
		if got := formatNumberedLines([]string{}, 1); got != "" {
			t.Fatalf("formatNumberedLines([], 1) = %q, want empty", got)
		}
		if got := formatNumberedLines([]string{""}, 1); got != "   1: " {
			t.Fatalf("formatNumberedLines([\"\"], 1) = %q, want %q", got, "   1: ")
		}

		sampleLines := []string{"first", "", "third\twith\ttabs", "fourth — unicode", "fifth"}
		startLines := []int{1, 8, 9, 10, 98, 99, 100, 998, 999, 1000, 9998, 9999, 10000, 99998, 99999, 100000, 123456}
		for _, start := range startLines {
			got := formatNumberedLines(sampleLines, start)
			want := refFormatNumberedLines(sampleLines, start)
			if got != want {
				t.Fatalf("formatNumberedLines(start=%d) mismatch:\ngot:\n%q\nwant:\n%q", start, got, want)
			}

			var b strings.Builder
			b.WriteString("HEADER\n")
			appendNumberedLines(&b, sampleLines, start)
			if b.String() != "HEADER\n"+want {
				t.Fatalf("appendNumberedLines(start=%d) mismatch:\ngot:\n%q\nwant:\n%q", start, b.String(), "HEADER\n"+want)
			}
		}
	})

	t.Run("appendBoundedNumberedLinesAt_limits", func(t *testing.T) {
		sampleLines := []string{"alpha", "beta-line", "gamma", "delta-line", "epsilon"}
		startLines := []int{1, 998, 9998, 99998, 123456}
		for _, start := range startLines {
			firstLine := fmt.Sprintf("%4d: %s\n", start, sampleLines[0])
			secondLine := fmt.Sprintf("%4d: %s\n", start+1, sampleLines[1])
			thirdLine := fmt.Sprintf("%4d: %s\n", start+2, sampleLines[2])

			// Test with and without pre-existing prefix in the builder.
			for _, prefix := range []string{"", "--- head ---\n"} {
				pLen := len(prefix)
				limits := []int{
					-1,
					0,
					pLen,
					pLen + len(firstLine) - 1,
					pLen + len(firstLine),
					pLen + len(firstLine) + len(secondLine) - 1,
					pLen + len(firstLine) + len(secondLine),
					pLen + len(firstLine) + len(secondLine) + len(thirdLine) - 1,
					pLen + len(firstLine) + len(secondLine) + len(thirdLine),
					pLen + 1000,
				}
				for _, maxBytes := range limits {
					var gotB, wantB strings.Builder
					gotB.WriteString(prefix)
					wantB.WriteString(prefix)
					appendBoundedNumberedLinesAt(&gotB, sampleLines, start, maxBytes)
					refAppendBounded(&wantB, sampleLines, start, maxBytes)
					if gotB.String() != wantB.String() {
						t.Fatalf("appendBoundedNumberedLinesAt(start=%d, prefix=%q, maxBytes=%d) mismatch:\ngot:\n%q\nwant:\n%q",
							start, prefix, maxBytes, gotB.String(), wantB.String())
					}
					// Explicitly verify zero bytes written when first line exceeds maxBytes.
					if maxBytes > 0 && maxBytes < pLen+len(firstLine) && gotB.Len() != pLen {
						t.Fatalf("expected zero bytes written when first line exceeds maxBytes=%d (prefix=%d), got len=%d",
							maxBytes, pLen, gotB.Len())
					}
				}
			}
		}
	})

	t.Run("formatReadSmartOutlineWithSymbols_parity_and_truncation", func(t *testing.T) {
		lines := []string{
			"package demo",
			"func Alpha(x int) int { return x }",
			"type Server struct{}",
			"func (s *Server) Handle(w, r any) {}",
			"func Beta() {}",
		}
		text := strings.Join(lines, "\n")
		syms := []symbolInfo{
			{Kind: "func", Name: "Alpha", Signature: "(x int) int", Line: 2, EndLine: 9},
			{Kind: "type", Name: "Server", Line: 10, EndLine: 99},
			{Kind: "method", Receiver: "*Server", Name: "Handle", Signature: "(w, r any)", Line: 100, EndLine: 9999},
			{Kind: "func", Name: "Beta", Signature: "()", Line: 10000, EndLine: 123456},
			{Kind: "func", Name: "Gamma", Signature: "(a, b string) error", Line: 123457, EndLine: 200000},
		}

		refOutlineWithSymbols := func(rel string, lines []string, syms []symbolInfo, byteSize, share int, opts readSmartOptions) string {
			var b strings.Builder
			fmt.Fprintf(&b, "=== %s (%d lines, %d bytes) [outline — use fs.readFn/fs.readLines] ===\n", rel, len(lines), byteSize)
			symLimit := (share * 60) / 100
			if symLimit < b.Len()+120 {
				symLimit = share
			}
			fmt.Fprintf(&b, "symbols (%d):\n", len(syms))
			written := 0
			for _, sym := range syms {
				display := sym.Name + sym.Signature
				if sym.Receiver != "" {
					display = sym.Receiver + "." + sym.Name
				}
				line := fmt.Sprintf("  %s %s (%d-%d)\n", sym.Kind, display, sym.Line, sym.EndLine)
				if b.Len()+len(line) > symLimit && written > 0 {
					fmt.Fprintf(&b, "  ... (+%d more symbols)\n", len(syms)-written)
					break
				}
				b.WriteString(line)
				written++
			}
			if opts.HeadLines > 0 && share-b.Len() >= 120 {
				headEnd := min(opts.HeadLines, len(lines))
				fmt.Fprintf(&b, "--- head (1..%d) ---\n", headEnd)
				refAppendBounded(&b, lines[:headEnd], 1, share)
			}
			return b.String()
		}

		opts := readSmartOptions{HeadLines: 3, TailLines: 2, Symbols: true}
		// Cover very tight shares (truncation after 1st symbol), exact symbol boundaries, and generous shares.
		shares := []int{50, 120, 150, 180, 210, 240, 270, 300, 360, 450, 600, 1200}
		for _, share := range shares {
			got := formatReadSmartOutlineWithSymbolsFrom("demo.go", text, nil, lines, len(lines), syms, true, len(text), share, opts)
			want := refOutlineWithSymbols("demo.go", lines, syms, len(text), share, opts)
			if got != want {
				t.Fatalf("formatReadSmartOutlineWithSymbolsFrom(share=%d) mismatch:\ngot:\n%s\nwant:\n%s", share, got, want)
			}
		}
	})
}

func TestReadSmartStrconvFormattingAllocs(t *testing.T) {
	lines := make([]string, 200)
	for i := range lines {
		lines[i] = "func exampleHandler(ctx context.Context) error { return nil }"
	}

	if allocs := testing.AllocsPerRun(50, func() {
		var b strings.Builder
		b.Grow(32 * 1024)
		appendNumberedLines(&b, lines, 1)
	}); allocs > 1 {
		t.Fatalf("appendNumberedLines into pre-grown builder allocated %.1f times, want <= 1", allocs)
	}

	if allocs := testing.AllocsPerRun(50, func() {
		var b strings.Builder
		b.Grow(32 * 1024)
		appendBoundedNumberedLinesAt(&b, lines, 9990, 16*1024)
	}); allocs > 1 {
		t.Fatalf("appendBoundedNumberedLinesAt into pre-grown builder allocated %.1f times, want <= 1", allocs)
	}

	if allocs := testing.AllocsPerRun(50, func() {
		_ = formatNumberedLines(lines, 1)
	}); allocs > 1 {
		t.Fatalf("formatNumberedLines(start=1) allocated %.1f times, want <= 1", allocs)
	}

	if allocs := testing.AllocsPerRun(50, func() {
		_ = formatNumberedLines(lines, 9995)
	}); allocs > 1 {
		t.Fatalf("formatNumberedLines(start=9995) allocated %.1f times, want <= 1", allocs)
	}

	syms := make([]symbolInfo, 80)
	for i := range syms {
		syms[i] = symbolInfo{
			Kind:      "func",
			Name:      "Handler",
			Signature: "(ctx context.Context) error",
			Line:      i*10 + 1,
			EndLine:   i*10 + 8,
		}
	}
	opts := readSmartOptions{HeadLines: 30, TailLines: 15, Symbols: true}
	if allocs := testing.AllocsPerRun(50, func() {
		_ = formatReadSmartOutlineWithSymbolsFrom("demo.go", "", nil, lines, len(lines), syms, true, 12000, 4000, opts)
	}); allocs > 20 {
		t.Fatalf("formatReadSmartOutlineWithSymbolsFrom allocated %.1f times, want <= 20", allocs)
	}
}

func TestReadSmartGoBytesOutlineParity(t *testing.T) {
	opts := normalizeReadSmartOptions(readSmartOptions{
		MaxLines:  10,
		MaxBytes:  8200,
		HeadLines: 8,
		TailLines: 5,
		Symbols:   true,
	})

	var withSymsBuilder strings.Builder
	withSymsBuilder.WriteString("package demo\n\n// Header comment\n")
	for i := range 20 {
		fmt.Fprintf(&withSymsBuilder, "func Worker%02d(x int) int {\n\treturn x + %d\n}\n\n", i, i)
	}
	goWithSyms := withSymsBuilder.String()
	goWithSymsNoTrail := strings.TrimSuffix(goWithSyms, "\n")

	var noSymsBuilder strings.Builder
	noSymsBuilder.WriteString("package commentsonly\n")
	for i := range 30 {
		fmt.Fprintf(&noSymsBuilder, "// comment line %02d without any declarations\n", i)
	}
	goNoSyms := noSymsBuilder.String()
	goNoSymsNoTrail := strings.TrimSuffix(goNoSyms, "\n")

	// Malformed Go syntax (missing package clause + stray token) so both
	// extractGoSymbolsScan and extractGoSymbolsAST return ok == false,
	// exercising the brace-scanner fallback.
	var malformedBuilder strings.Builder
	malformedBuilder.WriteString("??? malformed header\n")
	for i := range 15 {
		fmt.Fprintf(&malformedBuilder, "func FallbackFn%02d(a int) {\n\t_ = a + %d\n}\n", i, i)
	}
	goMalformed := malformedBuilder.String()

	refOutlineSection := func(rel string, data []byte, share int) string {
		text := string(data)
		lines := strings.Split(text, "\n")
		sec := formatReadSmartOutlineWithSymbolsFrom(rel, text, nil, lines, len(lines), nil, false, len(data), share, opts)
		if !strings.HasSuffix(sec, "\n") {
			sec += "\n"
		}
		return sec
	}

	cases := []struct {
		name           string
		rel            string
		content        string
		expectNilLines bool
		expectSubstr   string
	}{
		{
			name:           "valid_with_symbols_trailing_nl",
			rel:            "valid.go",
			content:        goWithSyms,
			expectNilLines: true,
			expectSubstr:   "symbols (20):",
		},
		{
			name:           "valid_with_symbols_no_trailing_nl",
			rel:            "valid_notrail.go",
			content:        goWithSymsNoTrail,
			expectNilLines: true,
			expectSubstr:   "symbols (20):",
		},
		{
			name:           "valid_uppercase_ext",
			rel:            "UPPER.GO",
			content:        goWithSyms,
			expectNilLines: true,
			expectSubstr:   "symbols (20):",
		},
		{
			name:           "valid_zero_declarations_trailing_nl",
			rel:            "comments.go",
			content:        goNoSyms,
			expectNilLines: true,
			expectSubstr:   "--- tail (",
		},
		{
			name:           "valid_zero_declarations_no_trailing_nl",
			rel:            "comments_notrail.go",
			content:        goNoSymsNoTrail,
			expectNilLines: true,
			expectSubstr:   "--- tail (",
		},
		{
			name:           "empty_go_file",
			rel:            "empty.go",
			content:        "",
			expectNilLines: false,
			expectSubstr:   "=== empty.go (1 lines, 0 bytes)",
		},
		{
			name:           "malformed_go_brace_fallback",
			rel:            "broken.go",
			content:        goMalformed,
			expectNilLines: false,
			expectSubstr:   "FallbackFn00",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(tc.content)
			shares := []int{200, 400, 1200, 4000}
			if len(data) == 0 {
				// Force outline path for empty file by passing a tiny share smaller than fullHeader+body.
				shares = []int{10, 400}
			}

			for _, share := range shares {
				want := refOutlineSection(tc.rel, data, share)

				// Sequential path: SymbolsReady == false, Lines == nil.
				seqPrep, _ := prepareReadSmartEntry(readSmartEntry{Rel: tc.rel, Data: data}, opts)
				seqPrep.isSmall = false // force outline formatting even for empty.go
				var seqBuf strings.Builder
				appendReadSmartSection(&seqBuf, seqPrep, share, opts)
				if got := seqBuf.String(); got != want {
					t.Fatalf("sequential share=%d mismatch:\ngot:\n%s\nwant:\n%s", share, got, want)
				}

				// Parallel-prepared path: prepareSmartEntryWithSymbols -> appendReadSmartSection.
				parEntry := prepareSmartEntryWithSymbols(readSmartEntry{Rel: tc.rel, Data: data}, opts, 1)
				if tc.expectNilLines && parEntry.Lines != nil {
					t.Fatalf("prepareSmartEntryWithSymbols(%s) unexpectedly populated Lines (len=%d)", tc.rel, len(parEntry.Lines))
				}
				if !parEntry.SymbolsReady {
					t.Fatalf("prepareSmartEntryWithSymbols(%s) did not set SymbolsReady", tc.rel)
				}
				parPrep, _ := prepareReadSmartEntry(parEntry, opts)
				parPrep.isSmall = false
				var parBuf strings.Builder
				appendReadSmartSection(&parBuf, parPrep, share, opts)
				if got := parBuf.String(); got != want {
					t.Fatalf("parallel share=%d mismatch:\ngot:\n%s\nwant:\n%s", share, got, want)
				}

				if share >= 400 && tc.expectSubstr != "" && !strings.Contains(parBuf.String(), tc.expectSubstr) {
					t.Fatalf("share=%d output missing expected %q:\n%s", share, tc.expectSubstr, parBuf.String())
				}
			}
		})
	}

	// End-to-end readSmartFiles parity across sequential (n <= 4) and parallel (n > 4) batches.
	dir := t.TempDir()
	files := map[string]string{
		"a_syms.go":      goWithSyms,
		"b_nosyms.go":    goNoSyms,
		"c_malformed.go": goMalformed,
		"d_notrail.go":   goWithSymsNoTrail,
		"e_extra1.go":    goWithSyms,
		"f_extra2.go":    goNoSymsNoTrail,
	}
	for name, content := range files {
		mustWriteFile(t, filepath.Join(dir, name), content)
	}

	refBatchOutput := func(paths []string, batchOpts readSmartOptions) string {
		batchOpts = normalizeReadSmartOptions(batchOpts)
		var out strings.Builder
		remaining := batchOpts.MaxBytes
		for idx, rel := range paths {
			data := []byte(files[rel])
			share := computeReadSmartShare(remaining, len(paths), idx)
			sec := refOutlineSection(rel, data, share)
			out.WriteString(sec)
			remaining -= len(sec)
		}
		return strings.TrimRight(out.String(), "\n")
	}

	sb := &sandbox{
		root:            dir,
		realRoot:        dir,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}

	t.Run("batch_sequential_n4", func(t *testing.T) {
		paths := []string{"a_syms.go", "b_nosyms.go", "c_malformed.go", "d_notrail.go"}
		sb.ledger = newExecLedger()
		got, err := sb.readSmartFiles(paths, opts)
		if err != nil {
			t.Fatalf("readSmartFiles sequential failed: %v", err)
		}
		want := refBatchOutput(paths, opts)
		if got != want {
			t.Fatalf("sequential batch output mismatch:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("batch_parallel_n6", func(t *testing.T) {
		paths := []string{"a_syms.go", "b_nosyms.go", "c_malformed.go", "d_notrail.go", "e_extra1.go", "f_extra2.go"}
		sb.ledger = newExecLedger()
		got, err := sb.readSmartFiles(paths, opts)
		if err != nil {
			t.Fatalf("readSmartFiles parallel failed: %v", err)
		}
		want := refBatchOutput(paths, opts)
		if got != want {
			t.Fatalf("parallel batch output mismatch:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})
}

func TestReadSmartGoBytesNoFullSplitAllocs(t *testing.T) {
	var gb strings.Builder
	gb.WriteString("package allocdemo\n\n")
	for i := range 40 {
		fmt.Fprintf(&gb, "func Handler%03d(a, b int) int {\n", i)
		for j := range 45 {
			fmt.Fprintf(&gb, "\ta += b + %d // padding line to make body realistically sized for byte-window testing\n", i*100+j)
		}
		gb.WriteString("\treturn a\n}\n\n")
	}
	data := []byte(gb.String())
	if len(data) < 100_000 {
		t.Fatalf("expected >=100KB synthetic Go file, got %d bytes", len(data))
	}
	opts := normalizeReadSmartOptions(readSmartOptions{MaxLines: 100, MaxBytes: 8200, HeadLines: 15, TailLines: 10, Symbols: true})

	// Parallel preparation must avoid converting data to string or splitting all lines.
	if allocs := testing.AllocsPerRun(20, func() {
		e := prepareSmartEntryWithSymbols(readSmartEntry{Rel: "allocdemo.go", Data: data}, opts, 800)
		if !e.SymbolsReady || e.Lines != nil || len(e.Symbols) != 40 {
			t.Fatalf("unexpected prepared entry: ready=%v lines=%v syms=%d", e.SymbolsReady, e.Lines != nil, len(e.Symbols))
		}
	}); allocs > 5 {
		t.Fatalf("prepareSmartEntryWithSymbols allocated %.1f times, want <= 5", allocs)
	}
	prepRes := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			_ = prepareSmartEntryWithSymbols(readSmartEntry{Rel: "allocdemo.go", Data: data}, opts, 800)
		}
	})
	if gotBytes := prepRes.AllocedBytesPerOp(); gotBytes >= int64(len(data)) {
		t.Fatalf("prepareSmartEntryWithSymbols allocated %d B/op for %d-byte Go file, want < %d B/op (avoid full string/split copy)", gotBytes, len(data), len(data))
	}

	// Sequential outline rendering (SymbolsReady == false, Lines == nil) must also avoid full copy/split.
	seqPrep, _ := prepareReadSmartEntry(readSmartEntry{Rel: "allocdemo.go", Data: data}, opts)
	seqRes := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			var out strings.Builder
			appendReadSmartSection(&out, seqPrep, 1200, opts)
			if out.Len() == 0 {
				b.Fatal("empty section")
			}
		}
	})
	if gotBytes := seqRes.AllocedBytesPerOp(); gotBytes >= int64(len(data)) {
		t.Fatalf("sequential appendReadSmartSection allocated %d B/op for %d-byte Go file, want < %d B/op (avoid full string/split copy)", gotBytes, len(data), len(data))
	}
}

func BenchmarkFormatReadSmart(b *testing.B) {
	dir := b.TempDir()
	realRoot, err := filepath.EvalSymlinks(dir)
	if err != nil {
		realRoot = dir
	}
	mustMkdirAll(b, filepath.Join(dir, "pkg"))

	largeLogPaths := []string{"server.log"}
	largeLogStaged := map[string][]byte{
		filepath.Join(realRoot, "server.log"): makeSyntheticLinesData(5000, "2026-01-01T00:00:00Z INFO handler completed", true),
	}

	mixedPaths := make([]string, 0, 10)
	mixedStaged := make(map[string][]byte, 10)
	for i := range 5 {
		rel := fmt.Sprintf("pkg/small_%d.go", i)
		mixedPaths = append(mixedPaths, rel)
		mixedStaged[filepath.Join(realRoot, filepath.FromSlash(rel))] = makeSyntheticGoData(6)
	}
	for i := range 5 {
		rel := fmt.Sprintf("pkg/large_%d.go", i)
		mixedPaths = append(mixedPaths, rel)
		mixedStaged[filepath.Join(realRoot, filepath.FromSlash(rel))] = makeSyntheticGoData(150)
	}

	opts := readSmartOptions{MaxLines: 250, MaxBytes: 8200}

	runBench := func(b *testing.B, paths []string, staged map[string][]byte) {
		sb := &sandbox{
			root:            dir,
			realRoot:        realRoot,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          staged,
			ledger:          newExecLedger(),
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			sb.ledger = newExecLedger()
			if _, err := sb.readSmartFiles(paths, opts); err != nil {
				b.Fatalf("readSmartFiles failed: %v", err)
			}
		}
	}

	b.Run("LargeSingleFile5000Lines", func(b *testing.B) {
		runBench(b, largeLogPaths, largeLogStaged)
	})

	b.Run("MixedBatch10GoFiles", func(b *testing.B) {
		runBench(b, mixedPaths, mixedStaged)
	})
}

func makeSizedLinesFile(tb testing.TB, path string, targetBytes int, lineFn func(i int) string) int64 {
	tb.Helper()
	var b strings.Builder
	b.Grow(targetBytes + 256)
	for i := 1; b.Len() < targetBytes; i++ {
		b.WriteString(lineFn(i))
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0644); err != nil {
		tb.Fatalf("write %s: %v", path, err)
	}
	return int64(b.Len())
}

func TestReadSmartBoundedHeadTailAndExtensionGating(t *testing.T) {
	dir := t.TempDir()

	// 1. Non-code extensions must skip extractBraceSymbols even when lines look like function declarations.
	nonCodeExts := []string{".log", ".json", ".csv", ".txt", ".yaml", ".xml", ".md", ".bin"}
	fakeCodeLines := []string{
		"function fakeSymbol() {",
		"  return 42;",
		"}",
		"func FakeGoFunc() {",
		"}",
	}
	for _, ext := range nonCodeExts {
		rel := "sample" + ext
		if supportsSymbolExtraction(rel) {
			t.Fatalf("supportsSymbolExtraction(%q) = true, want false", rel)
		}
		if syms := extractSymbolsWithText(rel, "", fakeCodeLines); len(syms) != 0 {
			t.Fatalf("extractSymbolsWithText(%q) returned %d symbols, want 0", rel, len(syms))
		}
	}
	for _, rel := range []string{"main.go", "app.ts", "util.py", "lib.rs", "Billing.smali"} {
		if !supportsSymbolExtraction(rel) {
			t.Fatalf("supportsSymbolExtraction(%q) = false, want true", rel)
		}
	}

	newSB := func() *sandbox {
		return &sandbox{
			root:            dir,
			realRoot:        dir,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			ledger:          newExecLedger(),
		}
	}

	// 2. Large .log file with brace/function-like lines must use bounded reads (<64 KiB quota) and skip symbols.
	logPath := filepath.Join(dir, "server.log")
	logSize := makeSizedLinesFile(t, logPath, 2<<20, func(i int) string {
		return fmt.Sprintf("2026-01-01T00:00:00Z INFO req=%06d function fake_%d() { ok: true }", i, i)
	})
	sbLog := newSB()
	outLog, err := sbLog.readSmartFiles([]string{"server.log"}, readSmartOptions{Symbols: true})
	if err != nil {
		t.Fatalf("readSmart server.log failed: %v", err)
	}
	chargedLog := maxReadBytesPerExec - sbLog.ledger.remainingReadBytes()
	if chargedLog <= 0 || chargedLog >= 64<<10 {
		t.Fatalf("server.log charged %d quota bytes, want bounded (0 < n < 64 KiB)", chargedLog)
	}
	wantLogHdr := fmt.Sprintf("=== server.log (%d bytes) [outline", logSize)
	if !strings.Contains(outLog, wantLogHdr) {
		t.Fatalf("expected header %q in output, got:\n%s", wantLogHdr, outLog)
	}
	if strings.Contains(outLog, "symbols (") {
		t.Fatalf("expected no symbols section for .log file, got:\n%s", outLog)
	}
	if !strings.Contains(outLog, "--- head (1..") || !strings.Contains(outLog, "req=000001") {
		t.Fatalf("expected head lines in server.log outline, got:\n%s", outLog)
	}
	if !strings.Contains(outLog, "--- tail (last 15 lines) ---") {
		t.Fatalf("expected bounded tail label in server.log outline, got:\n%s", outLog)
	}

	// 3. Large .json file must also take bounded head/tail path (<64 KiB quota).
	jsonPath := filepath.Join(dir, "events.json")
	jsonSize := makeSizedLinesFile(t, jsonPath, 2<<20, func(i int) string {
		return fmt.Sprintf(`{"id":%d,"event":"tick","payload":"value-%06d"}`, i, i)
	})
	sbJSON := newSB()
	outJSON, err := sbJSON.readSmartFiles([]string{"events.json"}, readSmartOptions{Symbols: true})
	if err != nil {
		t.Fatalf("readSmart events.json failed: %v", err)
	}
	chargedJSON := maxReadBytesPerExec - sbJSON.ledger.remainingReadBytes()
	if chargedJSON <= 0 || chargedJSON >= 64<<10 {
		t.Fatalf("events.json charged %d quota bytes, want bounded (0 < n < 64 KiB)", chargedJSON)
	}
	if !strings.Contains(outJSON, fmt.Sprintf("=== events.json (%d bytes) [outline", jsonSize)) || !strings.Contains(outJSON, "--- tail (last 15 lines) ---") {
		t.Fatalf("unexpected events.json outline:\n%s", outJSON)
	}

	// 4. Large 2.2 MiB .go file: symbols:false uses bounded reads (<64 KiB quota); symbols:true extracts symbols.
	goPath := filepath.Join(dir, "handlers.go")
	var goBuilder strings.Builder
	goBuilder.WriteString("package handlers\n\n")
	for i := 1; goBuilder.Len() < 2_200_000; i++ {
		fmt.Fprintf(&goBuilder, "func Handle%05d(x int) int {\n\treturn x + %d\n}\n\n", i, i)
	}
	mustWriteFile(t, goPath, goBuilder.String())

	sbGoNoSym := newSB()
	outGoNoSym, err := sbGoNoSym.readSmartFiles([]string{"handlers.go"}, readSmartOptions{Symbols: false})
	if err != nil {
		t.Fatalf("readSmart handlers.go (symbols:false) failed: %v", err)
	}
	chargedGoNoSym := maxReadBytesPerExec - sbGoNoSym.ledger.remainingReadBytes()
	if chargedGoNoSym <= 0 || chargedGoNoSym >= 64<<10 {
		t.Fatalf("handlers.go (symbols:false) charged %d quota bytes, want < 64 KiB", chargedGoNoSym)
	}
	if strings.Contains(outGoNoSym, "symbols (") || !strings.Contains(outGoNoSym, "--- tail (last 15 lines) ---") {
		t.Fatalf("expected bounded head/tail outline for handlers.go with symbols:false, got:\n%s", outGoNoSym)
	}

	sbGoSym := newSB()
	outGoSym, err := sbGoSym.readSmartFiles([]string{"handlers.go"}, readSmartOptions{Symbols: true})
	if err != nil {
		t.Fatalf("readSmart handlers.go (symbols:true) failed: %v", err)
	}
	if !strings.Contains(outGoSym, "symbols (") || !strings.Contains(outGoSym, "Handle00001") || !strings.Contains(outGoSym, "--- head (1..") {
		t.Fatalf("expected symbol table and head for handlers.go with symbols:true, got:\n%s", outGoSym)
	}

	// 5. 8-file batch of 4.2 MiB .log files must use < 512 KiB of the 64 MiB quota.
	batchPaths := make([]string, 8)
	for i := range 8 {
		name := fmt.Sprintf("batch_%d.log", i)
		batchPaths[i] = name
		makeSizedLinesFile(t, filepath.Join(dir, name), 4_200_000, func(n int) string {
			return fmt.Sprintf("2026-01-01T00:00:00Z INFO worker=%d seq=%06d handled request ok", i, n)
		})
	}
	sbBatch := newSB()
	outBatch, err := sbBatch.readSmartFiles(batchPaths, readSmartOptions{Symbols: true, Optional: true})
	if err != nil {
		t.Fatalf("readSmart 8x4.2MiB batch failed: %v", err)
	}
	chargedBatch := maxReadBytesPerExec - sbBatch.ledger.remainingReadBytes()
	if chargedBatch <= 0 || chargedBatch >= 512<<10 {
		t.Fatalf("8x4.2MiB log batch charged %d quota bytes, want < 512 KiB", chargedBatch)
	}
	for _, name := range batchPaths {
		if !strings.Contains(outBatch, "=== "+name+" (") {
			t.Fatalf("missing %s in batch output", name)
		}
	}

	// 6. Staged in-memory file preserves exact existing behavior even when larger than maxBytes.
	sbStaged := newSB()
	stagedAbs := filepath.Join(dir, "staged.log")
	stagedData := makeSyntheticLinesData(400, "staged-line", true)
	sbStaged.staged[stagedAbs] = stagedData
	outStaged, err := sbStaged.readSmartFiles([]string{"staged.log"}, readSmartOptions{MaxBytes: 1200, Symbols: true})
	if err != nil {
		t.Fatalf("readSmart staged.log failed: %v", err)
	}
	if sbStaged.ledger.remainingReadBytes() != maxReadBytesPerExec {
		t.Fatalf("staged file read should not charge disk quota")
	}
	if !strings.Contains(outStaged, "=== staged.log (401 lines, ") {
		t.Fatalf("expected full in-memory line count header for staged.log, got:\n%s", outStaged)
	}
}

func TestReadSmartParallelOrdering(t *testing.T) {
	dir := t.TempDir()
	newSB := func() *sandbox {
		return &sandbox{
			root:            dir,
			realRoot:        dir,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			ledger:          newExecLedger(),
		}
	}

	const totalFiles = 60
	paths := make([]string, 0, totalFiles)
	for i := range totalFiles {
		switch {
		case i%15 == 14:
			// Missing optional file
			paths = append(paths, fmt.Sprintf("missing_%02d.go", i))
		case i%3 == 0:
			rel := fmt.Sprintf("pkg_%02d.go", i)
			paths = append(paths, rel)
			var b strings.Builder
			fmt.Fprintf(&b, "package p%02d\n\n", i)
			for fn := range 12 {
				fmt.Fprintf(&b, "func Func%02d_%02d(x int) int {\n\treturn x + %d\n}\n\n", i, fn, i+fn)
			}
			mustWriteFile(t, filepath.Join(dir, rel), b.String())
		default:
			rel := fmt.Sprintf("note_%02d.txt", i)
			paths = append(paths, rel)
			content := fmt.Sprintf("file %02d line 1\nfile %02d line 2\n", i, i)
			mustWriteFile(t, filepath.Join(dir, rel), content)
		}
	}

	// Verify deterministic exact input order across symbols:true and symbols:false with bounded MaxBytes.
	for _, symbols := range []bool{true, false} {
		var baseline string
		for run := range 3 {
			sb := newSB()
			// Also include a staged overlay override on one file.
			stagedAbs := filepath.Join(dir, paths[5])
			sb.staged[stagedAbs] = []byte("staged overlay content\nline 2\n")
			out, err := sb.readSmartFiles(paths, readSmartOptions{MaxBytes: 8200, Symbols: symbols, Optional: true})
			if err != nil {
				t.Fatalf("symbols=%v run=%d readSmartFiles failed: %v", symbols, run, err)
			}
			if run == 0 {
				baseline = out
			} else if out != baseline {
				t.Fatalf("symbols=%v run=%d produced non-deterministic output", symbols, run)
			}
			pos := 0
			for idx, rel := range paths {
				needle := "=== " + rel + " "
				found := strings.Index(out[pos:], needle)
				if found < 0 {
					t.Fatalf("symbols=%v missing or out-of-order header %q at index %d", symbols, needle, idx)
				}
				pos += found + len(needle)
			}
		}
	}

	// Verify allSmall && totalFullBytes <= MaxBytes full-file fast path preserves exact order across 55 files.
	smallPaths := make([]string, 55)
	for i := range smallPaths {
		rel := fmt.Sprintf("tiny_%02d.txt", i)
		smallPaths[i] = rel
		mustWriteBytes(t, filepath.Join(dir, rel), fmt.Appendf(nil, "val=%02d\n", i))
	}
	sbFull := newSB()
	outFull, err := sbFull.readSmartFiles(smallPaths, readSmartOptions{MaxBytes: 64_000, Symbols: true, Optional: true})
	if err != nil {
		t.Fatalf("small full-fit batch failed: %v", err)
	}
	if strings.Contains(outFull, "[outline") {
		t.Fatalf("expected full-file fast path without [outline], got:\n%s", outFull)
	}
	pos := 0
	for idx, rel := range smallPaths {
		needle := "=== " + rel + " ("
		found := strings.Index(outFull[pos:], needle)
		if found < 0 {
			t.Fatalf("full-fit batch missing or out-of-order header %q at index %d", needle, idx)
		}
		pos += found + len(needle)
	}
}

func TestReadSmartParallelErrorPrecedence(t *testing.T) {
	dir := t.TempDir()
	for i := range 30 {
		rel := fmt.Sprintf("ok_%02d.go", i)
		var b strings.Builder
		fmt.Fprintf(&b, "package ok\n\nfunc Ok%02d() int {\n\treturn %d\n}\n", i, i)
		for j := range 20 {
			fmt.Fprintf(&b, "func Extra%02d_%02d() int { return %d }\n", i, j, j)
		}
		mustWriteFile(t, filepath.Join(dir, rel), b.String())
	}
	newSB := func() *sandbox {
		return &sandbox{
			root:            dir,
			realRoot:        dir,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			ledger:          newExecLedger(),
		}
	}

	// 1. Path escape at index 2 precedes missing file at index 5 in the same wave.
	pathsEscapeFirst := make([]string, 20)
	for i := range pathsEscapeFirst {
		pathsEscapeFirst[i] = fmt.Sprintf("ok_%02d.go", i)
	}
	pathsEscapeFirst[2] = "../escape_first.go"
	pathsEscapeFirst[5] = "missing_later.go"
	for iter := range 10 {
		_, err := newSB().readSmartFiles(pathsEscapeFirst, readSmartOptions{MaxBytes: 8200, Symbols: true, Optional: false})
		if err == nil || !strings.Contains(err.Error(), "escape_first.go") || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("iter %d: expected path-escape error for ../escape_first.go, got: %v", iter, err)
		}
	}

	// 2. Missing file at index 1 precedes path escape at index 6 in the same wave.
	pathsMissingFirst := make([]string, 20)
	for i := range pathsMissingFirst {
		pathsMissingFirst[i] = fmt.Sprintf("ok_%02d.go", i)
	}
	pathsMissingFirst[1] = "missing_first.go"
	pathsMissingFirst[6] = "../escape_later.go"
	for iter := range 10 {
		_, err := newSB().readSmartFiles(pathsMissingFirst, readSmartOptions{MaxBytes: 8200, Symbols: true, Optional: false})
		if err == nil || !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "missing_first.go") {
			t.Fatalf("iter %d: expected missing-file error for missing_first.go, got: %v", iter, err)
		}
	}

	// 3. Error precedence in metadata-only tail after MaxBytes is exhausted.
	pathsTailErr := make([]string, 30)
	for i := range pathsTailErr {
		pathsTailErr[i] = fmt.Sprintf("ok_%02d.go", i)
	}
	pathsTailErr[24] = "missing_in_tail.go"
	pathsTailErr[27] = "../escape_in_tail.go"
	for iter := range 5 {
		_, err := newSB().readSmartFiles(pathsTailErr, readSmartOptions{MaxBytes: 1200, Symbols: true, Optional: false})
		if err == nil || !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "missing_in_tail.go") {
			t.Fatalf("iter %d: expected tail missing-file error for missing_in_tail.go, got: %v", iter, err)
		}
	}
}

func TestReadSmartLargeBatchQuotaRegression(t *testing.T) {
	dir := t.TempDir()

	// Build 80 Go files totaling > 64 MiB (~880 KiB each, ~70 MiB total).
	var template strings.Builder
	template.WriteString("package bigbatch\n\n")
	for fn := 1; template.Len() < 900_000; fn++ {
		fmt.Fprintf(&template, "func Compute%05d(x int) int {\n\tv := x + %d\n\treturn v * 3\n}\n\n", fn, fn)
	}
	fileBytes := []byte(template.String())

	const fileCount = 80
	paths := make([]string, fileCount)
	var totalBytes int64
	for i := range fileCount {
		rel := fmt.Sprintf("large_%02d.go", i)
		paths[i] = rel
		mustWriteBytes(t, filepath.Join(dir, rel), fileBytes)
		totalBytes += int64(len(fileBytes))
	}
	if totalBytes <= maxReadBytesPerExec {
		t.Fatalf("test fixture total %d bytes must exceed 64 MiB quota (%d)", totalBytes, maxReadBytesPerExec)
	}

	sb := &sandbox{
		root:            dir,
		realRoot:        dir,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}

	out, err := sb.readSmartFiles(paths, readSmartOptions{MaxBytes: 8200, Symbols: true, Optional: true})
	if err != nil {
		t.Fatalf("80-file (>64 MiB) readSmartFiles unexpectedly failed: %v", err)
	}

	charged := maxReadBytesPerExec - sb.ledger.remainingReadBytes()
	if charged <= 0 || charged >= maxReadBytesPerExec/2 {
		t.Fatalf("80-file batch charged %d quota bytes (total corpus %d), want 0 < charged < %d", charged, totalBytes, maxReadBytesPerExec/2)
	}

	// Verify all 80 headers appear in exact input order.
	pos := 0
	for idx, rel := range paths {
		needle := "=== " + rel + " ("
		found := strings.Index(out[pos:], needle)
		if found < 0 {
			t.Fatalf("missing or out-of-order header %q at index %d", needle, idx)
		}
		pos += found + len(needle)
	}
	if !strings.Contains(out, "symbols (") {
		t.Fatalf("expected early wave files to include symbol outlines")
	}
	// Last file must be a compact metadata-only header without full body line count.
	wantLast := fmt.Sprintf("=== %s (%d bytes) [outline", paths[fileCount-1], len(fileBytes))
	if !strings.Contains(out, wantLast) {
		t.Fatalf("expected compact metadata-only header %q for last file", wantLast)
	}
}

func TestReadSmartParallelContextCancel(t *testing.T) {
	dir := t.TempDir()
	paths := make([]string, 20)
	for i := range paths {
		rel := fmt.Sprintf("f_%02d.go", i)
		paths[i] = rel
		mustWriteFile(t, filepath.Join(dir, rel), "package p\nfunc F() {}\n")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sb := &sandbox{
		ctx:             ctx,
		root:            dir,
		realRoot:        dir,
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		staged:          make(map[string][]byte),
		ledger:          newExecLedger(),
	}
	_, err := sb.readSmartFiles(paths, readSmartOptions{MaxBytes: 8200, Symbols: true})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
	if sb.ledger.remainingReadBytes() != maxReadBytesPerExec {
		t.Fatalf("expected 0 quota bytes charged on cancelled context")
	}
}

func TestReadSmartMetadataOnlyTailBehavior(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "pkg")
	mustMkdirAll(t, sub)

	// Create enough early files to exhaust a small MaxBytes budget so tail files
	// run through the metadata-only wave path.
	var bigGo strings.Builder
	bigGo.WriteString("package pkg\n\n")
	for i := range 30 {
		fmt.Fprintf(&bigGo, "func Early%02d(x int) int {\n\treturn x + %d\n}\n\n", i, i)
	}
	paths := make([]string, 0, 14)
	for i := range 10 {
		rel := fmt.Sprintf("pkg/early_%02d.go", i)
		mustWriteFile(t, filepath.Join(dir, rel), bigGo.String())
		paths = append(paths, rel)
	}
	mustWriteFile(t, filepath.Join(dir, "pkg/tail_reg.go"), "package pkg\n// tail regular\n")
	mustWriteFile(t, filepath.Join(dir, "pkg/tail_staged.go"), "disk")
	paths = append(paths, "pkg/tail_reg.go", "pkg/tail_staged.go", "pkg/tail_missing.go")

	newSB := func() *sandbox {
		sb := &sandbox{
			root:            dir,
			realRoot:        dir,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			ledger:          newExecLedger(),
		}
		sb.staged[filepath.Join(dir, "pkg/tail_staged.go")] = []byte("staged-overlay-content")
		return sb
	}

	// Optional: true reports exact sizes for regular and staged tail files, and omits missing tail file cleanly.
	out, err := newSB().readSmartFiles(paths, readSmartOptions{MaxBytes: 1200, Symbols: true, Optional: true})
	if err != nil {
		t.Fatalf("readSmartFiles(optional tail): %v", err)
	}
	wantReg := fmt.Sprintf("=== pkg/tail_reg.go (%d bytes)", len("package pkg\n// tail regular\n"))
	if !strings.Contains(out, wantReg) {
		t.Fatalf("output missing %q:\n%s", wantReg, out)
	}
	wantStaged := fmt.Sprintf("=== pkg/tail_staged.go (%d bytes)", len("staged-overlay-content"))
	if !strings.Contains(out, wantStaged) {
		t.Fatalf("output missing %q:\n%s", wantStaged, out)
	}
	if !strings.Contains(out, "=== pkg/tail_missing.go [not found] ===") {
		t.Fatalf("output missing optional missing marker:\n%s", out)
	}

	// Optional: false returns os.ErrNotExist for the missing tail file.
	if _, err := newSB().readSmartFiles(paths, readSmartOptions{MaxBytes: 1200, Symbols: true, Optional: false}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("readSmartFiles(non-optional missing tail) = %v, want os.ErrNotExist", err)
	}

	// Directory in tail returns is a directory error.
	dirPaths := append(append([]string(nil), paths[:11]...), "pkg")
	if _, err := newSB().readSmartFiles(dirPaths, readSmartOptions{MaxBytes: 1200, Symbols: true, Optional: true}); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("readSmartFiles(dir in tail) = %v, want is a directory", err)
	}
}

func BenchmarkReadSmartLargeFiles(b *testing.B) {
	dir := b.TempDir()

	// 10.4 MiB .log file (~10,950,000 bytes)
	makeSizedLinesFile(b, filepath.Join(dir, "server.log"), 10_950_000, func(i int) string {
		return fmt.Sprintf("2026-01-01T00:00:00Z INFO request_id=%08d handler=api.v1.events status=200 latency_ms=12 msg=\"completed\"", i)
	})

	// 8.8 MiB .json file (~9,227,468 bytes)
	makeSizedLinesFile(b, filepath.Join(dir, "events.json"), 9_227_468, func(i int) string {
		return fmt.Sprintf(`{"ts":"2026-01-01T00:00:00Z","seq":%08d,"kind":"metric","name":"http.request.duration","value":12.34}`, i)
	})

	// 8-file batch of 4.2 MiB .log files
	batchPaths := make([]string, 8)
	for i := range 8 {
		name := fmt.Sprintf("batch_%d.log", i)
		batchPaths[i] = name
		makeSizedLinesFile(b, filepath.Join(dir, name), 4_380_000, func(n int) string {
			return fmt.Sprintf("2026-01-01T00:00:00Z INFO worker=%d seq=%08d status=200 path=/api/v1/items msg=\"ok\"", i, n)
		})
	}

	// 2.2 MiB .go file for symbols:false
	var goBuilder strings.Builder
	goBuilder.WriteString("package benchpkg\n\n")
	for i := 1; goBuilder.Len() < 2_200_000; i++ {
		fmt.Fprintf(&goBuilder, "func Handler%05d(x int) int {\n\tv := x + %d\n\treturn v * 2\n}\n\n", i, i)
	}
	mustWriteFile(b, filepath.Join(dir, "handlers.go"), goBuilder.String())

	// 100-file Go batch (~25 KiB each, ~2.5 MiB total) for parallel wave benchmarks
	goBatchDir := filepath.Join(dir, "gobatch")
	mustMkdirAll(b, goBatchDir)
	goBatchPaths := make([]string, 100)
	for i := range 100 {
		rel := fmt.Sprintf("gobatch/mod_%03d.go", i)
		goBatchPaths[i] = rel
		var gb strings.Builder
		fmt.Fprintf(&gb, "package gobatch\n\n// Module %03d generated for benchmark.\n", i)
		for f := range 40 {
			fmt.Fprintf(&gb, "func Mod%03dFn%02d(a, b int) int {\n\tx := a + %d\n\ty := b + %d\n\tif x > y {\n\t\treturn x - y\n\t}\n\treturn y - x\n}\n\n", i, f, i+f, f*2)
		}
		mustWriteFile(b, filepath.Join(dir, rel), gb.String())
	}

	runBench := func(b *testing.B, paths []string, opts readSmartOptions) {
		sb := &sandbox{
			root:            dir,
			realRoot:        dir,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			ledger:          newExecLedger(),
		}
		b.ReportAllocs()
		b.ResetTimer()
		var lastQuota int64
		for i := 0; i < b.N; i++ {
			sb.ledger = newExecLedger()
			out, err := sb.readSmartFiles(paths, opts)
			if err != nil {
				b.Fatalf("readSmartFiles failed: %v", err)
			}
			if len(out) == 0 {
				b.Fatal("empty output")
			}
			lastQuota = maxReadBytesPerExec - sb.ledger.remainingReadBytes()
		}
		b.ReportMetric(float64(lastQuota), "quota_B/op")
	}

	b.Run("Log10_4MiB", func(b *testing.B) {
		runBench(b, []string{"server.log"}, readSmartOptions{Symbols: true})
	})
	b.Run("JSON8_8MiB", func(b *testing.B) {
		runBench(b, []string{"events.json"}, readSmartOptions{Symbols: true})
	})
	b.Run("Batch8x4_2MiBLogs", func(b *testing.B) {
		runBench(b, batchPaths, readSmartOptions{Symbols: true, Optional: true})
	})
	b.Run("Go2_2MiBSymbolsFalse", func(b *testing.B) {
		runBench(b, []string{"handlers.go"}, readSmartOptions{Symbols: false})
	})
	b.Run("Batch100GoSymbolsTrue", func(b *testing.B) {
		runBench(b, goBatchPaths, readSmartOptions{MaxBytes: 8200, Symbols: true, Optional: true})
	})
	b.Run("Batch100GoSymbolsFalse", func(b *testing.B) {
		runBench(b, goBatchPaths, readSmartOptions{MaxBytes: 8200, Symbols: false, Optional: true})
	})
}
