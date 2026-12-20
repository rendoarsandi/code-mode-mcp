package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

func TestNetFetchOptionsEncodingAndAudit(t *testing.T) {
	dir := t.TempDir()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ua":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(r.Header.Get("User-Agent")))
		case "/bin":
			w.Header().Add("X-Multi", "a")
			w.Header().Add("X-Multi", "b")
			_, _ = w.Write([]byte{0x00, 0x01, 0xfe, 0xff})
		case "/badjson":
			_, _ = w.Write([]byte("{not-json"))
		case "/redir-evil":
			http.Redirect(w, r, "https://evil.example/nope", http.StatusFound)
		case "/read-err":
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()
	srvURL, _ := url.Parse(srv.URL)

	prevNet := setGlobalNetPolicy(&netPolicy{
		Enabled:             true,
		AllowHosts:          []string{srvURL.Hostname()},
		allowPrivateForTest: true,
	})
	defer setGlobalNetPolicy(prevNet)

	// 1. dryRun blocks mutating methods while allowing GET and HEAD.
	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		r := runCodeExec(ExecRequest{
			ReadOnly: false,
			DryRun:   true,
			Cwd:      dir,
			Code:     `net.fetch("` + srv.URL + `/ok", { method: "` + method + `" })`,
		})
		if !strings.Contains(r.Error, "not allowed in read-only or dryRun mode") {
			t.Fatalf("expected dryRun %s block, got %q", method, r.Error)
		}
	}
	rDryGet := runCodeExec(ExecRequest{
		ReadOnly: false,
		DryRun:   true,
		Cwd:      dir,
		Code:     `net.fetch("` + srv.URL + `/ok", { method: "GET" }).status`,
	})
	if rDryGet.Error != "" || rDryGet.Result != int64(200) {
		t.Fatalf("expected dryRun GET to succeed, err=%q res=%#v", rDryGet.Error, rDryGet.Result)
	}

	// 2. base64 encoding, header flattening, .json() rejection, and invalid JSON parse error.
	expectedB64 := base64.StdEncoding.EncodeToString([]byte{0x00, 0x01, 0xfe, 0xff})
	rB64 := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var res = net.fetch("` + srv.URL + `/bin", { encoding: "base64" });
var jsonErr = "";
try {
  res.json();
} catch (e) {
  jsonErr = String(e);
}
JSON.stringify({ body: res.body, bytes: res.bytes, multi: res.headers["X-Multi"], jsonErr: jsonErr });
`,
	})
	if rB64.Error != "" {
		t.Fatalf("rB64 error: %s", rB64.Error)
	}
	var b64Out struct {
		Body    string `json:"body"`
		Bytes   int    `json:"bytes"`
		Multi   string `json:"multi"`
		JsonErr string `json:"jsonErr"`
	}
	if err := json.Unmarshal([]byte(rB64.Result.(string)), &b64Out); err != nil {
		t.Fatal(err)
	}
	if b64Out.Body != expectedB64 || b64Out.Bytes != 4 || b64Out.Multi != "a, b" {
		t.Fatalf("unexpected base64 response: %+v", b64Out)
	}
	if !strings.Contains(b64Out.JsonErr, "json() requires utf8 encoding") {
		t.Fatalf("expected base64 json() error, got %q", b64Out.JsonErr)
	}

	rBadJSON := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `net.fetch("` + srv.URL + `/badjson").json()`,
	})
	if !strings.Contains(rBadJSON.Error, "json parse error") {
		t.Fatalf("expected json parse error, got %q", rBadJSON.Error)
	}

	// 3. Invalid options: missing URL (TypeError), non-object opts (TypeError), bad method/encoding/body size.
	invalidCases := []struct {
		name string
		code string
		want string
	}{
		{
			name: "missing_url",
			code: `net.fetch()`,
			want: "TypeError: net.fetch(url, opts?) requires url",
		},
		{
			name: "non_object_opts",
			code: `net.fetch("` + srv.URL + `/ok", "not-an-object")`,
			want: "TypeError: net.fetch(url, opts?): opts must be an object",
		},
		{
			name: "unsupported_method",
			code: `net.fetch("` + srv.URL + `/ok", { method: "TRACE" })`,
			want: `unsupported HTTP method "TRACE"`,
		},
		{
			name: "unsupported_encoding",
			code: `net.fetch("` + srv.URL + `/ok", { encoding: "latin1" })`,
			want: `unsupported encoding "latin1"`,
		},
		{
			name: "body_too_large",
			code: `net.fetch("` + srv.URL + `/ok", { method: "POST", body: "a".repeat(512 * 1024 + 1) })`,
			want: "request body exceeds",
		},
	}
	for _, tc := range invalidCases {
		r := runCodeExec(ExecRequest{
			ReadOnly: false,
			Cwd:      dir,
			Code:     tc.code,
		})
		if !strings.Contains(r.Error, tc.want) {
			t.Fatalf("%s: expected error containing %q, got %q", tc.name, tc.want, r.Error)
		}
	}

	// 4. Default User-Agent vs caller-provided User-Agent.
	rUA := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: `
var defUA = net.fetch("` + srv.URL + `/ua").body;
var customUA = net.fetch("` + srv.URL + `/ua", { headers: { "User-Agent": "custom-agent/1.0" } }).body;
JSON.stringify({ defUA: defUA, customUA: customUA });
`,
	})
	if rUA.Error != "" {
		t.Fatalf("rUA error: %s", rUA.Error)
	}
	var uaOut struct {
		DefUA    string `json:"defUA"`
		CustomUA string `json:"customUA"`
	}
	if err := json.Unmarshal([]byte(rUA.Result.(string)), &uaOut); err != nil {
		t.Fatal(err)
	}
	if uaOut.DefUA != "code-mode-mcp/"+serverVersion || uaOut.CustomUA != "custom-agent/1.0" {
		t.Fatalf("unexpected User-Agent values: %+v", uaOut)
	}

	// 5. Audit net events on success, client.Do failure, and response body read failure.
	auditPath := filepath.Join(dir, "net-audit.jsonl")
	logger, err := openAuditLogger(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	prevAudit := setGlobalAuditLogger(logger)
	defer func() {
		setGlobalAuditLogger(prevAudit)
		_ = logger.Close()
	}()

	rOk := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `net.fetch("` + srv.URL + `/ok").status`,
	})
	if rOk.Error != "" {
		t.Fatalf("rOk error: %s", rOk.Error)
	}
	rDoErr := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `net.fetch("` + srv.URL + `/redir-evil")`,
	})
	if !strings.Contains(rDoErr.Error, "redirect blocked") {
		t.Fatalf("expected redirect blocked error, got %q", rDoErr.Error)
	}
	rReadErr := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     `net.fetch("` + srv.URL + `/read-err")`,
	})
	if rReadErr.Error == "" {
		t.Fatal("expected body read error on truncated hijacked response")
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
		t.Fatalf("expected 3 audit entries, got %d:\n%s", len(lines), string(raw))
	}
	var entries [3]auditEntry
	for i, line := range lines {
		if err := json.Unmarshal([]byte(line), &entries[i]); err != nil {
			t.Fatalf("unmarshal audit entry %d: %v", i, err)
		}
		if len(entries[i].NetRequests) != 1 {
			t.Fatalf("entry %d: expected 1 net request, got %+v", i, entries[i].NetRequests)
		}
	}
	okEv := entries[0].NetRequests[0]
	if okEv.Method != "GET" || okEv.Status != 200 || okEv.Bytes != len(`{"ok":true}`) || okEv.Error != "" {
		t.Fatalf("unexpected success audit event: %+v", okEv)
	}
	doErrEv := entries[1].NetRequests[0]
	if doErrEv.Method != "GET" || doErrEv.Status != 0 || !strings.Contains(doErrEv.Error, "redirect blocked") {
		t.Fatalf("unexpected client.Do error audit event: %+v", doErrEv)
	}
	readErrEv := entries[2].NetRequests[0]
	if readErrEv.Method != "GET" || readErrEv.Status != 200 || readErrEv.Error == "" {
		t.Fatalf("unexpected body read error audit event: %+v", readErrEv)
	}
}
