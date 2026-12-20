package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDefaultSessionPersistenceIsolationAndVars(t *testing.T) {
	dir := t.TempDir()
	prev := getServerDefaultSession()
	setServerDefaultSession("test-default-" + t.Name())
	defer setServerDefaultSession(prev)

	// Read-only turn 1 sets vars and verifies session metadata.
	r1 := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var myCount = 42;
var myFiles = ["a.go", "b.go"];
var myName = "polybot";
print(session.id(), session.persistent(), session.evalCount());
JSON.stringify(session.vars());
`,
	})
	if r1.Error != "" {
		t.Fatalf("r1 error: %s", r1.Error)
	}
	if !strings.Contains(r1.Stdout, "true 1") {
		t.Fatalf("unexpected r1 stdout: %q", r1.Stdout)
	}
	resStr, ok := r1.Result.(string)
	if !ok {
		t.Fatalf("expected string result, got %T (%v)", r1.Result, r1.Result)
	}
	if !strings.Contains(resStr, `"name":"myCount"`) || !strings.Contains(resStr, `"type":"number"`) {
		t.Fatalf("expected myCount in session.vars(), got %s", resStr)
	}
	if !strings.Contains(resStr, `"name":"myFiles"`) || !strings.Contains(resStr, `"isArray":true`) || !strings.Contains(resStr, `"length":2`) {
		t.Fatalf("expected myFiles metadata in session.vars(), got %s", resStr)
	}
	if strings.Contains(resStr, "polybot") || strings.Contains(resStr, "a.go") {
		t.Fatalf("session.vars() must not dump variable values, got %s", resStr)
	}
	if strings.Contains(resStr, `"name":"fs"`) || strings.Contains(resStr, `"name":"session"`) || strings.Contains(resStr, `"name":"Object"`) {
		t.Fatalf("session.vars() must exclude host/builtin globals, got %s", resStr)
	}

	// Read-only turn 2 sees turn 1 state.
	r2 := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `({ id: session.id(), evalCount: session.evalCount(), sum: myCount + 1 })`,
	})
	if r2.Error != "" {
		t.Fatalf("r2 error: %s", r2.Error)
	}
	m2, ok := r2.Result.(map[string]any)
	if !ok || m2["evalCount"] != int64(2) || m2["sum"] != int64(43) {
		t.Fatalf("unexpected r2 result: %#v", r2.Result)
	}

	// Read-write call with same default session MUST be isolated from read-only VM.
	rw := runCodeExec(ExecRequest{
		ReadOnly: false,
		Cwd:      dir,
		Code:     `({ hasMyCount: typeof myCount !== "undefined", evalCount: session.evalCount() })`,
	})
	if rw.Error != "" {
		t.Fatalf("rw error: %s", rw.Error)
	}
	mrw, ok := rw.Result.(map[string]any)
	if !ok || mrw["hasMyCount"] != false || mrw["evalCount"] != int64(1) {
		t.Fatalf("expected ro/rw isolation, got %#v", rw.Result)
	}

	// Explicit sessionId overrides default session.
	override := runCodeExec(ExecRequest{
		ReadOnly:  true,
		Cwd:       dir,
		SessionId: "explicit-" + t.Name(),
		Code:      `({ id: session.id(), hasMyCount: typeof myCount !== "undefined" })`,
	})
	if override.Error != "" {
		t.Fatalf("override error: %s", override.Error)
	}
	mov, ok := override.Result.(map[string]any)
	if !ok || mov["hasMyCount"] != false || mov["id"] != "explicit-"+t.Name() {
		t.Fatalf("expected explicit session override, got %#v", override.Result)
	}

	// Persistent let redeclaration gets actionable hint.
	l1 := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `let dupVar = 1;`,
	})
	if l1.Error != "" {
		t.Fatalf("l1 error: %s", l1.Error)
	}
	l2 := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `let dupVar = 2;`,
	})
	if l2.Error == "" || !strings.Contains(l2.Error, "use var for reusable names") {
		t.Fatalf("expected persistent redeclaration hint, got %q", l2.Error)
	}

	// Ephemeral call reports persistent: false.
	setServerDefaultSession("")
	eph := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `session.info()`,
	})
	if eph.Error != "" {
		t.Fatalf("eph error: %s", eph.Error)
	}
	meph := eph.Result.(map[string]any)
	if meph["persistent"] != false || meph["id"] != "" || meph["evalCount"] != 0 {
		t.Fatalf("unexpected ephemeral session info: %#v", meph)
	}
}

func TestReadManyAndGrepManyParallel(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"a.go":   "package a\nfunc Alpha() {}\n// CALL Beta()\n",
		"b.go":   "package b\nfunc Beta() {}\n// CALL Gamma()\n",
		"c.go":   "package c\nfunc Gamma() {}\n// NOTE Alpha\n",
		"d.go":   "package d\nfunc Delta() {}\n// line2\n// line3\n// line4\n",
		"e.go":   "package e\nfunc Epsilon() {}\n// CALL Delta()\n",
		"f.go":   "package f\nfunc Zeta() {}\n// CALL Epsilon()\n",
		"bin.dat": "abc\x00def",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// fs.readMany: 6+ items triggers parallel wave path, supports line slices, missing optional, binary, truncation.
	r := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var res = fs.readMany([
  "a.go",
  { path: "d.go", startLine: 2, endLine: 4, numbered: true },
  "missing.go",
  "bin.dat",
  "b.go",
  "c.go"
], { maxBytesPerFile: 120 });
if (!Array.isArray(res) || res.map(function(x){ return x.path; }).length !== 6) throw new Error("not JS array");
JSON.stringify(res);
`,
	})
	if r.Error != "" {
		t.Fatalf("readMany error: %s", r.Error)
	}
	var got []readManyResult
	if err := json.Unmarshal([]byte(r.Result.(string)), &got); err != nil {
		t.Fatalf("unmarshal readMany: %v", err)
	}
	if len(got) != 6 {
		t.Fatalf("expected 6 results, got %d", len(got))
	}
	if !got[0].Exists || got[0].Path != "a.go" || !strings.Contains(got[0].Text, "func Alpha") {
		t.Fatalf("unexpected item 0: %+v", got[0])
	}
	if !got[1].Exists || got[1].StartLine != 2 || got[1].EndLine != 4 || !strings.Contains(got[1].Text, "2:func Delta") {
		t.Fatalf("unexpected item 1: %+v", got[1])
	}
	if got[2].Exists || got[2].Error == "" {
		t.Fatalf("expected missing optional item 2, got %+v", got[2])
	}
	if !got[3].Exists || got[3].Error != "binary file" {
		t.Fatalf("expected binary file marker on item 3, got %+v", got[3])
	}

	// optional: false fails on missing file.
	rFail := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `fs.readMany(["a.go", "nope.go"], { optional: false })`,
	})
	if rFail.Error == "" {
		t.Fatalf("expected error for missing file with optional:false")
	}

	// Truncation check.
	rTrunc := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `fs.readMany(["d.go"], { maxBytesPerFile: 10 })`,
	})
	if rTrunc.Error != "" {
		t.Fatalf("readMany trunc error: %s", rTrunc.Error)
	}
	tArr := rTrunc.Result.([]any)
	tItem := tArr[0].(readManyResult)
	if !tItem.Truncated {
		t.Fatalf("expected truncated:true, got %+v", tItem)
	}

	// fs.readMany sees staged edits in code_exec.
	rStaged := runCodeExec(ExecRequest{
		ReadOnly: false,
		DryRun:   true,
		Cwd:      dir,
		Code: `
fs.edit("a.go", "Alpha", "AlphaStaged");
var res = fs.readMany(["a.go"]);
res[0].text;
`,
	})
	if rStaged.Error != "" || !strings.Contains(rStaged.Result.(string), "AlphaStaged") {
		t.Fatalf("expected staged edit visible to readMany, err=%q res=%#v", rStaged.Error, rStaged.Result)
	}

	// fs.grepMany single-pass grouped search + mixed object spec.
	g := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var hits = fs.grepMany([
  /func Alpha/,
  { pattern: "CALL \\w+", name: "calls", maxHits: 3 },
  { pattern: "epsilon", glob: "e.go", maxHits: 5 }
], "*.go");
JSON.stringify({ totalHits: hits.totalHits, truncated: hits.truncated, items: hits });
`,
	})
	if g.Error != "" {
		t.Fatalf("grepMany error: %s", g.Error)
	}
	var gm struct {
		TotalHits int              `json:"totalHits"`
		Truncated bool             `json:"truncated"`
		Items     []grepManyResult `json:"items"`
	}
	if err := json.Unmarshal([]byte(g.Result.(string)), &gm); err != nil {
		t.Fatalf("unmarshal grepMany: %v", err)
	}
	if len(gm.Items) != 3 {
		t.Fatalf("expected 3 grepMany results, got %d", len(gm.Items))
	}
	if gm.Items[0].Count != 1 || gm.Items[0].Hits[0].File != "a.go" {
		t.Fatalf("unexpected item 0: %+v", gm.Items[0])
	}
	if gm.Items[1].Name != "calls" || gm.Items[1].Count != 3 || !gm.Items[1].Truncated || !gm.Truncated {
		t.Fatalf("unexpected item 1 (expect truncated at 3): %+v (top trunc=%v)", gm.Items[1], gm.Truncated)
	}
	if gm.Items[2].Count != 0 {
		// Case-sensitive string pattern "epsilon" should not match "Epsilon".
		t.Fatalf("expected case-sensitive miss on item 2, got %+v", gm.Items[2])
	}
}

func TestAsyncAwaitHintsAndPromiseUnwrap(t *testing.T) {
	dir := t.TempDir()

	// Top-level await triggers a targeted hint mentioning async wrappers and parallel helpers.
	rTopAwait := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `await Promise.resolve(1);`,
	})
	if rTopAwait.Error == "" || !strings.Contains(rTopAwait.Error, "fs.readMany") || !strings.Contains(rTopAwait.Error, "fs.grepMany") {
		t.Fatalf("expected targeted top-level await hint, got %q", rTopAwait.Error)
	}

	// async function + await settles synchronously and unwraps fulfilled Promise result.
	rAsync := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `(async function run() { var a = await Promise.all([Promise.resolve(10), 20]); return a[0] + a[1]; })();`,
	})
	if rAsync.Error != "" || rAsync.Result != int64(30) {
		t.Fatalf("expected async/await Promise.all to unwrap to 30, err=%q res=%#v", rAsync.Error, rAsync.Result)
	}

	rFulfilled := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `Promise.all([Promise.resolve(1), Promise.resolve(2), 3])`,
	})
	if rFulfilled.Error != "" {
		t.Fatalf("Promise.all error: %s", rFulfilled.Error)
	}
	arr, ok := rFulfilled.Result.([]any)
	if !ok || len(arr) != 3 || arr[0] != int64(1) || arr[2] != int64(3) {
		t.Fatalf("expected unwrapped Promise.all [1,2,3], got %#v", rFulfilled.Result)
	}

	rRejected := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `Promise.reject("boom")`,
	})
	if !strings.Contains(rRejected.Error, "Promise rejected: boom") {
		t.Fatalf("expected rejected promise error, got %q", rRejected.Error)
	}

	rPending := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `new Promise(function() {})`,
	})
	if rPending.Error != "" {
		t.Fatalf("unexpected error on pending promise: %s", rPending.Error)
	}
	if s, ok := rPending.Result.(string); !ok || !strings.Contains(s, "pending Promise") || !strings.Contains(s, "no async event loop") {
		t.Fatalf("expected pending promise hint, got %#v", rPending.Result)
	}
}

func TestAuditLogRecordsExecShellAndErrors(t *testing.T) {
	dir := t.TempDir()
	auditPath := filepath.Join(t.TempDir(), "nested", "audit.jsonl")
	logger, err := openAuditLogger(auditPath)
	if err != nil {
		t.Fatalf("openAuditLogger: %v", err)
	}
	prev := setGlobalAuditLogger(logger)
	defer func() {
		setGlobalAuditLogger(prev)
		_ = logger.Close()
	}()

	// Verify 0600 permissions.
	if info, err := os.Stat(auditPath); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 audit file mode, got %o", info.Mode().Perm())
	}

	r1 := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `print("hi")`,
	})
	if r1.Error != "" {
		t.Fatalf("r1 error: %s", r1.Error)
	}
	r2 := runCodeExec(ExecRequest{
		ReadOnly: false,
		Cwd:      dir,
		Code:     `fs.write("x.txt", "hello"); sh.parallel(["echo one", "echo two"]);`,
	})
	if r2.Error != "" {
		t.Fatalf("r2 error: %s", r2.Error)
	}
	r3 := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `const = broken;`,
	})
	if r3.Error == "" {
		t.Fatal("expected syntax error")
	}

	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 audit lines, got %d:\n%s", len(lines), string(raw))
	}
	var e1, e2, e3 auditEntry
	if err := json.Unmarshal([]byte(lines[0]), &e1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &e2); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[2]), &e3); err != nil {
		t.Fatal(err)
	}
	if e1.Tool != "code_read" || e1.CodeHash == "" {
		t.Fatalf("unexpected e1: %+v", e1)
	}
	if e2.Tool != "code_exec" || len(e2.EditedFiles) != 1 || e2.EditedFiles[0] != "x.txt" || len(e2.ShellCommands) != 2 {
		t.Fatalf("unexpected e2: %+v", e2)
	}
	if e3.Error == "" || !strings.Contains(e3.Error, "SyntaxError") {
		t.Fatalf("unexpected e3: %+v", e3)
	}
}

func TestNetFetchSecurityAndBehavior(t *testing.T) {
	dir := t.TempDir()

	// Disabled by default: net is undefined.
	prev := setGlobalNetPolicy(nil)
	defer setGlobalNetPolicy(prev)
	rOff := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `typeof net`,
	})
	if rOff.Error != "" || rOff.Result != "undefined" {
		t.Fatalf("expected net undefined when disabled, err=%q res=%#v", rOff.Error, rOff.Result)
	}

	// Host allowlist matching rules.
	allow := parseFetchAllowHosts("API.Example.com, *.trusted.org, https://foo.bar:8443/path")
	if !isHostAllowed("api.example.com", allow) || !isHostAllowed("api.example.com.", allow) {
		t.Fatalf("expected exact host match in %v", allow)
	}
	if !isHostAllowed("sub.trusted.org", allow) || isHostAllowed("trusted.org", allow) || isHostAllowed("eviltrusted.org", allow) {
		t.Fatalf("wildcard host check failed for %v", allow)
	}
	if !isHostAllowed("foo.bar", allow) || isHostAllowed("evil.com", allow) {
		t.Fatalf("normalized host check failed for %v", allow)
	}

	// SSRF IP blocking.
	blocked := []string{
		"127.0.0.1", "::1", "::ffff:127.0.0.1",
		"10.0.0.1", "172.16.5.4", "192.168.1.2",
		"169.254.169.254", "fe80::1", "100.64.0.1",
		"0.0.0.0", "224.0.0.1", "255.255.255.255",
	}
	for _, s := range blocked {
		if !isBlockedIP(netip.MustParseAddr(s)) {
			t.Fatalf("expected IP %s to be blocked", s)
		}
	}
	allowedIPs := []string{"93.184.216.34", "2606:2800:220:1:248:1893:25c8:1946"}
	for _, s := range allowedIPs {
		if isBlockedIP(netip.MustParseAddr(s)) {
			t.Fatalf("expected public IP %s to be allowed", s)
		}
	}

	// URL validation: fail-closed empty allowlist, bad scheme, userinfo.
	emptyPol := &netPolicy{Enabled: true}
	if _, err := validateFetchURL("https://example.com", emptyPol); err == nil {
		t.Fatal("expected empty allowlist to fail closed")
	}
	pol := &netPolicy{Enabled: true, AllowHosts: []string{"example.com"}}
	for _, bad := range []string{"file:///etc/passwd", "ftp://example.com/a", "https://u:p@example.com/", "https://evil.com/"} {
		if _, err := validateFetchURL(bad, pol); err == nil {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}

	// Live httptest server for SSRF guard + allowed local test mode.
	var sawAuthOnRedirect string
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuthOnRedirect = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("other"))
	}))
	defer otherSrv.Close()
	otherURL, _ := url.Parse(otherSrv.URL)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"method":"` + r.Method + `"}`))
		case "/big":
			_, _ = w.Write([]byte(strings.Repeat("x", 100)))
		case "/redir-evil":
			http.Redirect(w, r, "https://evil.example/secret", http.StatusFound)
		case "/redir-other":
			http.Redirect(w, r, otherSrv.URL+"/x", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL, _ := url.Parse(srv.URL)

	// SSRF dial guard blocks 127.0.0.1 even when host is allowlisted.
	setGlobalNetPolicy(&netPolicy{Enabled: true, AllowHosts: []string{srvURL.Hostname()}})
	rSSRF := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `net.fetch(` + `"` + srv.URL + `/json")`,
	})
	if !strings.Contains(rSSRF.Error, "SSRF guard") {
		t.Fatalf("expected SSRF guard block on loopback, got %q", rSSRF.Error)
	}

	// Test-only private-IP bypass on the same host tests full fetch semantics.
	sid := "net-toggle-" + t.Name()
	setGlobalNetPolicy(&netPolicy{Enabled: true, AllowHosts: []string{srvURL.Hostname(), otherURL.Hostname()}, allowPrivateForTest: true})

	rGet := runCodeExec(ExecRequest{
		ReadOnly:  true,
		SessionId: sid,
		Cwd:       dir,
		Code: `
var res = net.fetch("` + srv.URL + `/json");
var big = net.fetch("` + srv.URL + `/big", { maxBytes: 20 });
JSON.stringify({ ok: res.ok, status: res.status, data: res.json(), bigTrunc: big.truncated, bigBytes: big.bytes });
`,
	})
	if rGet.Error != "" {
		t.Fatalf("rGet error: %s", rGet.Error)
	}
	if !strings.Contains(rGet.Result.(string), `"method":"GET"`) || !strings.Contains(rGet.Result.(string), `"bigTrunc":true`) || !strings.Contains(rGet.Result.(string), `"bigBytes":20`) {
		t.Fatalf("unexpected rGet: %s", rGet.Result.(string))
	}

	// Read-only mode blocks POST; exec mode allows POST.
	rROPost := runCodeExec(ExecRequest{
		ReadOnly:  true,
		SessionId: sid,
		Cwd:       dir,
		Code:      `net.fetch("` + srv.URL + `/json", { method: "POST" })`,
	})
	if !strings.Contains(rROPost.Error, "not allowed in read-only") {
		t.Fatalf("expected read-only POST block, got %q", rROPost.Error)
	}

	rRWPost := runCodeExec(ExecRequest{
		ReadOnly: false,
		Cwd:      dir,
		Code:     `net.fetch("` + srv.URL + `/json", { method: "POST", body: "hi" }).json().method`,
	})
	if rRWPost.Error != "" || rRWPost.Result != "POST" {
		t.Fatalf("expected exec POST to succeed, err=%q res=%#v", rRWPost.Error, rRWPost.Result)
	}

	// Redirect to non-allowlisted host is blocked.
	rRedir := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `net.fetch("` + srv.URL + `/redir-evil")`,
	})
	if !strings.Contains(rRedir.Error, "redirect blocked") {
		t.Fatalf("expected redirect block, got %q", rRedir.Error)
	}

	// Cross-host redirect strips Authorization and Cookie headers.
	redirClient := buildSafeHTTPClient(&netPolicy{Enabled: true, AllowHosts: []string{"a.example.com", "b.example.com"}}, 0)
	prevReq, _ := http.NewRequest("GET", "https://a.example.com/start", nil)
	prevReq.Header.Set("Authorization", "Bearer secret")
	prevReq.Header.Set("Cookie", "sid=abc")
	nextReq, _ := http.NewRequest("GET", "https://b.example.com/end", nil)
	nextReq.Header.Set("Authorization", "Bearer secret")
	nextReq.Header.Set("Cookie", "sid=abc")
	if err := redirClient.CheckRedirect(nextReq, []*http.Request{prevReq}); err != nil {
		t.Fatalf("expected allowlisted redirect to pass: %v", err)
	}
	if nextReq.Header.Get("Authorization") != "" || nextReq.Header.Get("Cookie") != "" {
		t.Fatalf("expected Authorization/Cookie stripped on cross-host redirect, got %v", nextReq.Header)
	}
	_ = sawAuthOnRedirect

	// Toggling global net policy off unbinds net in existing persistent session.
	setGlobalNetPolicy(nil)
	rAfterOff := runCodeExec(ExecRequest{
		ReadOnly:  true,
		SessionId: sid,
		Cwd:       dir,
		Code:      `typeof net`,
	})
	if rAfterOff.Error != "" || rAfterOff.Result != "undefined" {
		t.Fatalf("expected net unbound after disabling policy, err=%q res=%#v", rAfterOff.Error, rAfterOff.Result)
	}
}

func TestFSReadManyLineCountsFormattingAndUTF8Truncation(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"empty.txt":     "",
		"lf_nl.txt":     "alpha\nbeta\n",
		"lf_nonl.txt":   "alpha\nbeta",
		"crlf_nl.txt":   "alpha\r\nbeta\r\n",
		"crlf_nonl.txt": "alpha\r\nbeta",
		"bare_cr.txt":   "alpha\r",
		"only_nl.txt":   "\n",
		"only_crlf.txt": "\r\n",
		"utf8.txt":      "ab€c", // 6 bytes: 'a', 'b', 0xE2, 0x82, 0xAC, 'c'
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Unnumbered reads: exact line counts and raw text preservation.
	rPlain := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `JSON.stringify(fs.readMany([
			"empty.txt", "lf_nl.txt", "lf_nonl.txt", "crlf_nl.txt",
			"crlf_nonl.txt", "bare_cr.txt", "only_nl.txt", "only_crlf.txt"
		]))`,
	})
	if rPlain.Error != "" {
		t.Fatalf("unnumbered readMany error: %s", rPlain.Error)
	}
	var plain []readManyResult
	if err := json.Unmarshal([]byte(rPlain.Result.(string)), &plain); err != nil {
		t.Fatalf("unmarshal plain: %v", err)
	}
	wantPlain := []struct {
		path    string
		lines   int
		endLine int
		text    string
	}{
		{"empty.txt", 0, 0, ""},
		{"lf_nl.txt", 2, 2, "alpha\nbeta\n"},
		{"lf_nonl.txt", 2, 2, "alpha\nbeta"},
		{"crlf_nl.txt", 2, 2, "alpha\r\nbeta\r\n"},
		{"crlf_nonl.txt", 2, 2, "alpha\r\nbeta"},
		{"bare_cr.txt", 1, 1, "alpha\r"},
		{"only_nl.txt", 1, 1, "\n"},
		{"only_crlf.txt", 1, 1, "\r\n"},
	}
	for i, w := range wantPlain {
		got := plain[i]
		if !got.Exists || got.Path != w.path || got.Lines != w.lines || got.EndLine != w.endLine || got.Text != w.text {
			t.Fatalf("plain[%d] (%s): got %+v, want lines=%d endLine=%d text=%q", i, w.path, got, w.lines, w.endLine, w.text)
		}
	}

	// Numbered reads: strip \r from \r\n, keep bare \r, exact line counts.
	rNum := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `JSON.stringify(fs.readMany([
			"empty.txt", "lf_nl.txt", "lf_nonl.txt", "crlf_nl.txt",
			"crlf_nonl.txt", "bare_cr.txt", "only_nl.txt", "only_crlf.txt"
		], { numbered: true }))`,
	})
	if rNum.Error != "" {
		t.Fatalf("numbered readMany error: %s", rNum.Error)
	}
	var numbered []readManyResult
	if err := json.Unmarshal([]byte(rNum.Result.(string)), &numbered); err != nil {
		t.Fatalf("unmarshal numbered: %v", err)
	}
	wantNum := []struct {
		path    string
		lines   int
		endLine int
		text    string
	}{
		{"empty.txt", 0, 0, ""},
		{"lf_nl.txt", 2, 2, "1:alpha\n2:beta"},
		{"lf_nonl.txt", 2, 2, "1:alpha\n2:beta"},
		{"crlf_nl.txt", 2, 2, "1:alpha\n2:beta"},
		{"crlf_nonl.txt", 2, 2, "1:alpha\n2:beta"},
		{"bare_cr.txt", 1, 1, "1:alpha\r"},
		{"only_nl.txt", 1, 1, "1:"},
		{"only_crlf.txt", 1, 1, "1:"},
	}
	for i, w := range wantNum {
		got := numbered[i]
		if !got.Exists || got.Path != w.path || got.Lines != w.lines || got.EndLine != w.endLine || got.Text != w.text {
			t.Fatalf("numbered[%d] (%s): got %+v, want lines=%d endLine=%d text=%q", i, w.path, got, w.lines, w.endLine, w.text)
		}
	}

	// UTF-8 multi-byte truncation boundaries on disk files.
	for _, tc := range []struct {
		cap  int
		want string
	}{
		{3, "ab"},  // splits inside 3-byte €
		{4, "ab"},  // splits inside 3-byte €
		{5, "ab€"}, // ends cleanly right after €
	} {
		rUTF8 := runCodeExec(ExecRequest{
			ReadOnly: true,
			Cwd:      dir,
			Code:     fmt.Sprintf(`JSON.stringify(fs.readMany(["utf8.txt"], { maxBytesPerFile: %d })[0])`, tc.cap),
		})
		if rUTF8.Error != "" {
			t.Fatalf("utf8 cap=%d error: %s", tc.cap, rUTF8.Error)
		}
		var item readManyResult
		if err := json.Unmarshal([]byte(rUTF8.Result.(string)), &item); err != nil {
			t.Fatalf("unmarshal utf8 cap=%d: %v", tc.cap, err)
		}
		if !item.Truncated || item.Text != tc.want || !utf8.ValidString(item.Text) {
			t.Fatalf("utf8 cap=%d: got truncated=%v text=%q valid=%v, want text=%q", tc.cap, item.Truncated, item.Text, utf8.ValidString(item.Text), tc.want)
		}
	}

	// UTF-8 truncation boundary on staged edits.
	rStagedUTF8 := runCodeExec(ExecRequest{
		ReadOnly: false,
		DryRun:   true,
		Cwd:      dir,
		Code: `
fs.write("staged_utf8.txt", "xy€z");
JSON.stringify(fs.readMany(["staged_utf8.txt"], { maxBytesPerFile: 4 })[0]);
`,
	})
	if rStagedUTF8.Error != "" {
		t.Fatalf("staged utf8 error: %s", rStagedUTF8.Error)
	}
	var stagedItem readManyResult
	if err := json.Unmarshal([]byte(rStagedUTF8.Result.(string)), &stagedItem); err != nil {
		t.Fatalf("unmarshal staged utf8: %v", err)
	}
	if !stagedItem.Truncated || stagedItem.Text != "xy" || !utf8.ValidString(stagedItem.Text) {
		t.Fatalf("staged utf8: got %+v, want truncated=true text=%q", stagedItem, "xy")
	}

	// Direct check of formatCompactNumberedLines across digit boundaries.
	if got := formatCompactNumberedLines(nil, 1); got != "" {
		t.Fatalf("formatCompactNumberedLines(nil) = %q, want empty", got)
	}
	if got := formatCompactNumberedLines([]string{"nine", "ten", "eleven"}, 9); got != "9:nine\n10:ten\n11:eleven" {
		t.Fatalf("formatCompactNumberedLines digit boundary = %q", got)
	}
}

func TestReadFileWithCapBinaryQuotaAndSentinel(t *testing.T) {
	dir := t.TempDir()

	// 1. Early binary NUL rejection charges only the sniffed prefix, not the full file size.
	binPath := filepath.Join(dir, "large.bin")
	binPayload := bytes.Repeat([]byte{'A'}, 256*1024)
	binPayload[128] = 0
	if err := os.WriteFile(binPath, binPayload, 0o644); err != nil {
		t.Fatal(err)
	}

	newSB := func(remainingBudget int64) *sandbox {
		sb := &sandbox{
			root:            dir,
			realRoot:        dir,
			originals:       make(map[string]origFileSnap),
			absByRel:        make(map[string]string),
			committedOnDisk: make(map[string]bool),
			staged:          make(map[string][]byte),
			ledger:          newExecLedger(),
		}
		if remainingBudget < maxReadBytesPerExec {
			if err := sb.ledger.recordReadBytes(maxReadBytesPerExec - remainingBudget); err != nil {
				t.Fatal(err)
			}
		}
		return sb
	}

	sbBin := newSB(maxReadBytesPerExec)
	_, size, truncated, isBinary, err := readFileWithCap(sbBin, binPath, maxScanFileBytes)
	if err != nil {
		t.Fatalf("binary readFileWithCap err: %v", err)
	}
	if !isBinary || truncated || size != int64(len(binPayload)) {
		t.Fatalf("binary readFileWithCap: isBinary=%v truncated=%v size=%d, want true/false/%d", isBinary, truncated, size, len(binPayload))
	}
	charged := maxReadBytesPerExec - sbBin.ledger.remainingReadBytes()
	if charged <= 0 || charged > int64(scanStreamSniffBytes) {
		t.Fatalf("expected early binary sniff to charge <= %d bytes, charged %d", scanStreamSniffBytes, charged)
	}

	// 2. Remaining read quota smaller than maxBytes returns errReadQuotaExceeded instead of silently truncating.
	txtPath := filepath.Join(dir, "text.txt")
	if err := os.WriteFile(txtPath, bytes.Repeat([]byte("hello world\n"), 400), 0o644); err != nil {
		t.Fatal(err)
	}
	sbQuota := newSB(1024)
	_, _, truncated, isBinary, err = readFileWithCap(sbQuota, txtPath, 4096)
	if !errors.Is(err, errReadQuotaExceeded) {
		t.Fatalf("expected errReadQuotaExceeded when remaining quota < maxBytes, got err=%v truncated=%v isBinary=%v", err, truncated, isBinary)
	}

	// 3. NUL byte at the overflow sentinel index maxBytes must not misclassify an oversized text file as binary.
	sentinelPath := filepath.Join(dir, "sentinel.txt")
	sentinelPayload := append(bytes.Repeat([]byte{'x'}, 100), 0, 'y', 'z')
	if err := os.WriteFile(sentinelPath, sentinelPayload, 0o644); err != nil {
		t.Fatal(err)
	}
	sbSentinel := newSB(maxReadBytesPerExec)
	data, size, truncated, isBinary, err := readFileWithCap(sbSentinel, sentinelPath, 100)
	if err != nil {
		t.Fatalf("sentinel disk readFileWithCap err: %v", err)
	}
	if isBinary || !truncated || len(data) != 100 || size != int64(len(sentinelPayload)) {
		t.Fatalf("sentinel disk: isBinary=%v truncated=%v len=%d size=%d", isBinary, truncated, len(data), size)
	}

	// Same sentinel guarantee for staged files, plus NUL inside maxBytes detected as binary.
	stagedSentinelPath := filepath.Join(dir, "staged_sentinel.txt")
	sbSentinel.staged[stagedSentinelPath] = sentinelPayload
	data, size, truncated, isBinary, err = readFileWithCap(sbSentinel, stagedSentinelPath, 100)
	if err != nil {
		t.Fatalf("sentinel staged readFileWithCap err: %v", err)
	}
	if isBinary || !truncated || len(data) != 100 || size != int64(len(sentinelPayload)) {
		t.Fatalf("sentinel staged: isBinary=%v truncated=%v len=%d size=%d", isBinary, truncated, len(data), size)
	}

	stagedBinPath := filepath.Join(dir, "staged_bin.dat")
	sbSentinel.staged[stagedBinPath] = []byte("abc\x00def")
	_, size, truncated, isBinary, err = readFileWithCap(sbSentinel, stagedBinPath, 100)
	if err != nil || !isBinary || truncated || size != 7 {
		t.Fatalf("staged binary: err=%v isBinary=%v truncated=%v size=%d", err, isBinary, truncated, size)
	}
}

func BenchmarkFSReadMany(b *testing.B) {
	dir := b.TempDir()
	line := "const value = computeMetric(input, offset, threshold);\n" // 55 bytes
	content := strings.Repeat(line, 954)                                // ~52,470 bytes (~51.25 KB)
	paths := make([]string, 50)
	for i := range paths {
		name := fmt.Sprintf("file_%02d.js", i)
		paths[i] = name
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	pathsJSON, err := json.Marshal(paths)
	if err != nil {
		b.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		numbered bool
	}{
		{"Unnumbered_50x51KB", false},
		{"Numbered_50x51KB", true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			code := fmt.Sprintf(`fs.readMany(%s, { numbered: %t }).length`, string(pathsJSON), tc.numbered)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				res := runCodeExec(ExecRequest{
					ReadOnly: true,
					Cwd:      dir,
					Code:     code,
				})
				if res.Error != "" {
					b.Fatalf("fs.readMany error: %s", res.Error)
				}
			}
		})
	}
}

