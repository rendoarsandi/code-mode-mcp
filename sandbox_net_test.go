package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func tlsConfigForTestServer(srv *httptest.Server) *tls.Config {
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return &tls.Config{RootCAs: pool}
}

func TestNetFetchKeepAliveConnectionReuse(t *testing.T) {
	dir := t.TempDir()

	var newConns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ping":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("pong"))
		case "/big":
			_, _ = w.Write([]byte(strings.Repeat("a", 1024)))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()

	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}

	prev := setGlobalNetPolicy(&netPolicy{
		Enabled:                true,
		AllowHosts:             []string{srvURL.Hostname()},
		allowPrivateForTest:    true,
		tlsClientConfigForTest: tlsConfigForTestServer(srv),
	})
	defer setGlobalNetPolicy(prev)

	// 10 sequential requests within a single script should reuse 1 TLS/TCP connection.
	res := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: fmt.Sprintf(`
var ok = 0;
for (var i = 0; i < 10; i++) {
  var r = net.fetch(%q);
  if (r.ok && r.body === "pong") ok++;
}
ok;
`, srv.URL+"/ping"),
	})
	if res.Error != "" {
		t.Fatalf("single-script fetch failed: %s", res.Error)
	}
	if fmt.Sprint(res.Result) != "10" {
		t.Fatalf("expected 10 ok responses, got %#v", res.Result)
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("expected 1 TLS connection for 10 sequential fetches, got %d", got)
	}

	// 5 separate stateless invocations should continue reusing the same pooled connection.
	for i := 0; i < 5; i++ {
		r := runCodeExec(ExecRequest{
			ReadOnly: true,
			Cwd:      dir,
			Code:     fmt.Sprintf(`net.fetch(%q).body`, srv.URL+"/ping"),
		})
		if r.Error != "" || r.Result != "pong" {
			t.Fatalf("invocation %d failed: err=%q res=%#v", i, r.Error, r.Result)
		}
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("expected 1 TLS connection across separate invocations, got %d", got)
	}

	// Truncated response closes cleanly without breaking subsequent fetches.
	truncRes := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     fmt.Sprintf(`var r = net.fetch(%q, { maxBytes: 16 }); JSON.stringify({ trunc: r.truncated, bytes: r.bytes })`, srv.URL+"/big"),
	})
	if truncRes.Error != "" {
		t.Fatalf("truncated fetch failed: %s", truncRes.Error)
	}
	if truncRes.Result != `{"trunc":true,"bytes":16}` {
		t.Fatalf("unexpected truncated result: %#v", truncRes.Result)
	}

	afterTrunc := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     fmt.Sprintf(`net.fetch(%q).body`, srv.URL+"/ping"),
	})
	if afterTrunc.Error != "" || afterTrunc.Result != "pong" {
		t.Fatalf("fetch after truncation failed: err=%q res=%#v", afterTrunc.Error, afterTrunc.Result)
	}
}

func TestNetPolicySwapClosesIdleAndIsolatesPools(t *testing.T) {
	dir := t.TempDir()

	var newConns atomic.Int64
	closedCh := make(chan struct{}, 16)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			newConns.Add(1)
		case http.StateClosed:
			select {
			case closedCh <- struct{}{}:
			default:
			}
		}
	}
	srv.StartTLS()
	defer srv.Close()

	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	tlsCfg := tlsConfigForTestServer(srv)

	polA := &netPolicy{
		Enabled:                true,
		AllowHosts:             []string{srvURL.Hostname()},
		allowPrivateForTest:    true,
		tlsClientConfigForTest: tlsCfg,
	}
	prev := setGlobalNetPolicy(polA)
	defer setGlobalNetPolicy(prev)

	// Clients built from the same policy share the same Transport.
	c1 := buildSafeHTTPClient(polA, time.Second)
	c2 := buildSafeHTTPClient(polA, 2*time.Second)
	if c1.Transport != c2.Transport {
		t.Fatal("expected buildSafeHTTPClient to share Transport for the same policy")
	}
	if c1.Timeout != time.Second || c2.Timeout != 2*time.Second {
		t.Fatalf("expected per-client timeouts preserved, got %v and %v", c1.Timeout, c2.Timeout)
	}

	// Establish a pooled connection under policy A.
	rA := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     fmt.Sprintf(`net.fetch(%q).body`, srv.URL),
	})
	if rA.Error != "" || rA.Result != "ok" {
		t.Fatalf("policy A fetch failed: err=%q res=%#v", rA.Error, rA.Result)
	}
	if got := newConns.Load(); got != 1 {
		t.Fatalf("expected 1 connection under policy A, got %d", got)
	}

	// Swap to policy B with allowPrivateForTest=false:
	// 1) Policy A's idle connection must be closed.
	// 2) Policy B must NOT reuse policy A's connection; SSRF guard must block loopback.
	polB := &netPolicy{
		Enabled:                true,
		AllowHosts:             []string{srvURL.Hostname()},
		allowPrivateForTest:    false,
		tlsClientConfigForTest: tlsCfg,
	}
	setGlobalNetPolicy(polB)

	select {
	case <-closedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for policy A idle connection to close after policy swap")
	}

	if buildSafeHTTPClient(polB, time.Second).Transport == c1.Transport {
		t.Fatal("expected distinct Transport instances for distinct policies")
	}

	rB := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     fmt.Sprintf(`net.fetch(%q).body`, srv.URL),
	})
	if !strings.Contains(rB.Error, "SSRF guard") {
		t.Fatalf("expected SSRF guard error under policy B, got err=%q res=%#v", rB.Error, rB.Result)
	}

	// Swap to policy C with allowPrivateForTest=true: must dial a new connection.
	polC := &netPolicy{
		Enabled:                true,
		AllowHosts:             []string{srvURL.Hostname()},
		allowPrivateForTest:    true,
		tlsClientConfigForTest: tlsCfg,
	}
	setGlobalNetPolicy(polC)

	rC := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     fmt.Sprintf(`net.fetch(%q).body`, srv.URL),
	})
	if rC.Error != "" || rC.Result != "ok" {
		t.Fatalf("policy C fetch failed: err=%q res=%#v", rC.Error, rC.Result)
	}
	if got := newConns.Load(); got != 2 {
		t.Fatalf("expected 2 total connections after policy swap, got %d", got)
	}

	// Clearing policy via closeGlobalNetPolicy closes policy C's idle connection.
	closeGlobalNetPolicy()
	select {
	case <-closedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for policy C idle connection to close on closeGlobalNetPolicy")
	}
}

func TestNetFetchBase64Encoding(t *testing.T) {
	dir := t.TempDir()

	payload := make([]byte, 512*1024)
	for i := range payload {
		payload[i] = byte(i % 256)
	}
	expectedB64 := base64.StdEncoding.EncodeToString(payload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	srvURL, _ := url.Parse(srv.URL)
	prev := setGlobalNetPolicy(&netPolicy{
		Enabled:             true,
		AllowHosts:          []string{srvURL.Hostname()},
		allowPrivateForTest: true,
	})
	defer setGlobalNetPolicy(prev)

	res := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     fmt.Sprintf(`var r = net.fetch(%q, { encoding: "base64", maxBytes: %d }); ({ body: r.body, bytes: r.bytes, trunc: r.truncated })`, srv.URL, len(payload)),
	})
	if res.Error != "" {
		t.Fatalf("base64 fetch failed: %s", res.Error)
	}
	m, ok := res.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected result type %T", res.Result)
	}
	if m["body"] != expectedB64 {
		t.Fatalf("base64 body mismatch (got len %d, want len %d)", len(fmt.Sprint(m["body"])), len(expectedB64))
	}
	if fmt.Sprint(m["bytes"]) != fmt.Sprint(len(payload)) || m["trunc"] != false {
		t.Fatalf("unexpected metadata: bytes=%v trunc=%v", m["bytes"], m["trunc"])
	}

	// json() must still reject base64 encoding.
	jsonErr := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     fmt.Sprintf(`net.fetch(%q, { encoding: "base64", maxBytes: %d }).json()`, srv.URL, len(payload)),
	})
	if !strings.Contains(jsonErr.Error, "requires utf8 encoding") {
		t.Fatalf("expected utf8 requirement error, got %q", jsonErr.Error)
	}
}

func BenchmarkBuildSafeHTTPClientLoopbackHTTPS20(b *testing.B) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	srvURL, _ := url.Parse(srv.URL)
	policy := &netPolicy{
		Enabled:                true,
		AllowHosts:             []string{srvURL.Hostname()},
		allowPrivateForTest:    true,
		tlsClientConfigForTest: tlsConfigForTestServer(srv),
	}
	defer policy.closeIdleConnections()

	// Warm up connection pool.
	client := buildSafeHTTPClient(policy, 5*time.Second)
	resp, err := client.Get(srv.URL)
	if err != nil {
		b.Fatalf("warmup failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := 0; j < 20; j++ {
			c := buildSafeHTTPClient(policy, 5*time.Second)
			r, err := c.Get(srv.URL)
			if err != nil {
				b.Fatalf("request failed: %v", err)
			}
			_, _ = io.ReadAll(io.LimitReader(r.Body, defaultNetMaxBytes+1))
			_ = r.Body.Close()
		}
	}
}

func BenchmarkNetFetchLoopbackHTTPS20(b *testing.B) {
	dir := b.TempDir()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	srvURL, _ := url.Parse(srv.URL)
	prev := setGlobalNetPolicy(&netPolicy{
		Enabled:                true,
		AllowHosts:             []string{srvURL.Hostname()},
		allowPrivateForTest:    true,
		tlsClientConfigForTest: tlsConfigForTestServer(srv),
	})
	defer setGlobalNetPolicy(prev)

	code := fmt.Sprintf(`
for (var i = 0; i < 20; i++) {
  var r = net.fetch(%q);
  if (!r.ok) throw new Error("status " + r.status);
}
20;
`, srv.URL)

	// Warm up connection pool.
	if res := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: code}); res.Error != "" {
		b.Fatalf("warmup failed: %s", res.Error)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if res := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: code}); res.Error != "" {
			b.Fatalf("fetch failed: %s", res.Error)
		}
	}
}

func BenchmarkNetFetchBase64(b *testing.B) {
	dir := b.TempDir()
	payload := make([]byte, 256*1024)
	for i := range payload {
		payload[i] = byte(i % 256)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	srvURL, _ := url.Parse(srv.URL)
	prev := setGlobalNetPolicy(&netPolicy{
		Enabled:             true,
		AllowHosts:          []string{srvURL.Hostname()},
		allowPrivateForTest: true,
	})
	defer setGlobalNetPolicy(prev)

	code := fmt.Sprintf(`net.fetch(%q, { encoding: "base64", maxBytes: %d }).bytes`, srv.URL, len(payload))
	if res := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: code}); res.Error != "" {
		b.Fatalf("warmup failed: %s", res.Error)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if res := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: code}); res.Error != "" {
			b.Fatalf("fetch failed: %s", res.Error)
		}
	}
}
