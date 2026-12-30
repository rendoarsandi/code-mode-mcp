package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dop251/goja"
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

type partialErrReader struct {
	data []byte
	pos  int
	err  error
}

func (r *partialErrReader) Read(p []byte) (int, error) {
	if r.pos < len(r.data) {
		n := copy(p, r.data[r.pos:])
		r.pos += n
		return n, nil
	}
	return 0, r.err
}

func TestReadBoundedResponseBody(t *testing.T) {
	t.Run("exact Content-Length at maxBytes fits without realloc via stack sentinel", func(t *testing.T) {
		const maxBytes = 4096
		payload := bytes.Repeat([]byte("a"), maxBytes)
		var buf netBodyBuffer
		defer buf.Release()
		hasMore, err := buf.readFrom(bytes.NewReader(payload), maxBytes, int64(len(payload)), true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if hasMore {
			t.Fatalf("expected hasMore=false for exact maxBytes payload")
		}
		got := buf.Bytes()
		if !bytes.Equal(got, payload) {
			t.Fatalf("payload mismatch: got %d bytes, want %d", len(got), len(payload))
		}
		if cap(got) != maxBytes {
			t.Fatalf("expected exact cap=%d (stack sentinel, no +1 realloc), got %d", maxBytes, cap(got))
		}
	})

	t.Run("oversized and hostile Content-Length never allocates past limit", func(t *testing.T) {
		const limit = 1025
		payload := bytes.Repeat([]byte("b"), 2000)
		for _, cl := range []int64{1 << 40, math.MaxInt64, 5000} {
			got, err := readBoundedResponseBody(bytes.NewReader(payload), limit, cl)
			if err != nil {
				t.Fatalf("cl=%d unexpected err: %v", cl, err)
			}
			if len(got) != limit {
				t.Fatalf("cl=%d len=%d, want %d", cl, len(got), limit)
			}
			if cap(got) != limit {
				t.Fatalf("cl=%d cap=%d, want %d", cl, cap(got), limit)
			}
		}
	})

	t.Run("under-reported Content-Length grows up to limit", func(t *testing.T) {
		payload := bytes.Repeat([]byte("c"), 2048)
		got, err := readBoundedResponseBody(bytes.NewReader(payload), 4096, 8)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("payload mismatch: got %d bytes, want %d", len(got), len(payload))
		}
		if cap(got) > 4096 {
			t.Fatalf("cap=%d exceeded limit 4096", cap(got))
		}
	})

	t.Run("missing chunked Content-Length caps capacity at limit", func(t *testing.T) {
		const limit = 3000
		payload := bytes.Repeat([]byte("d"), 2500)
		got, err := readBoundedResponseBody(bytes.NewReader(payload), limit, -1)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("payload mismatch: got %d bytes, want %d", len(got), len(payload))
		}
		if cap(got) > limit {
			t.Fatalf("cap=%d overshot limit %d", cap(got), limit)
		}
	})

	t.Run("empty body", func(t *testing.T) {
		for _, cl := range []int64{0, -1} {
			got, err := readBoundedResponseBody(bytes.NewReader(nil), 1024, cl)
			if err != nil {
				t.Fatalf("cl=%d unexpected err: %v", cl, err)
			}
			if len(got) != 0 {
				t.Fatalf("cl=%d expected empty slice, got %d bytes", cl, len(got))
			}
		}
	})

	t.Run("partial bytes returned alongside read error", func(t *testing.T) {
		wantErr := errors.New("connection reset")
		r := &partialErrReader{data: []byte("partial-data"), err: wantErr}
		got, err := readBoundedResponseBody(r, 1024, 100)
		if !errors.Is(err, wantErr) {
			t.Fatalf("expected error %v, got %v", wantErr, err)
		}
		if string(got) != "partial-data" {
			t.Fatalf("expected partial bytes %q, got %q", "partial-data", string(got))
		}
	})

	t.Run("non-positive limit", func(t *testing.T) {
		got, err := readBoundedResponseBody(bytes.NewReader([]byte("abc")), 0, 3)
		if err != nil || got != nil {
			t.Fatalf("expected (nil, nil), got (%v, %v)", got, err)
		}
	})
}

func TestNetFetchBodyBufferingAndEdgeCases(t *testing.T) {
	dir := t.TempDir()

	exactPayload := strings.Repeat("x", 4096)
	largePayload := strings.Repeat("y", 8192)
	chunkedPayload := strings.Repeat("z", 6000)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/exact":
			w.Header().Set("Content-Length", strconv.Itoa(len(exactPayload)))
			_, _ = w.Write([]byte(exactPayload))
		case "/large":
			w.Header().Set("Content-Length", strconv.Itoa(len(largePayload)))
			_, _ = w.Write([]byte(largePayload))
		case "/chunked":
			flusher, ok := w.(http.Flusher)
			for i := 0; i < len(chunkedPayload); i += 1000 {
				end := min(i+1000, len(chunkedPayload))
				_, _ = w.Write([]byte(chunkedPayload[i:end]))
				if ok {
					flusher.Flush()
				}
			}
		case "/empty":
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
		case "/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"hello":"world","n":42}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	srvURL, _ := url.Parse(srv.URL)
	policy := &netPolicy{
		Enabled:             true,
		AllowHosts:          []string{srvURL.Hostname()},
		allowPrivateForTest: true,
	}
	prev := setGlobalNetPolicy(policy)
	defer setGlobalNetPolicy(prev)

	// Exact Content-Length == maxBytes (utf8 & base64), no truncation.
	res := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: fmt.Sprintf(`
var rUtf8 = net.fetch(%q, { maxBytes: %d });
var rB64 = net.fetch(%q, { encoding: "base64", maxBytes: %d });
var rLarge = net.fetch(%q, { maxBytes: 1024 });
var rChunk = net.fetch(%q, { maxBytes: 8192 });
var rChunkTrunc = net.fetch(%q, { maxBytes: 1500 });
var rEmptyUtf8 = net.fetch(%q);
var rEmptyB64 = net.fetch(%q, { encoding: "base64" });
var rJson = net.fetch(%q);
JSON.stringify({
  exactUtf8Len: rUtf8.body.length,
  exactUtf8Bytes: rUtf8.bytes,
  exactUtf8Trunc: rUtf8.truncated,
  exactB64Len: rB64.body.length,
  exactB64Bytes: rB64.bytes,
  exactB64Trunc: rB64.truncated,
  largeLen: rLarge.body.length,
  largeBytes: rLarge.bytes,
  largeTrunc: rLarge.truncated,
  chunkLen: rChunk.body.length,
  chunkTrunc: rChunk.truncated,
  chunkTruncLen: rChunkTrunc.body.length,
  chunkTruncFlag: rChunkTrunc.truncated,
  emptyUtf8: rEmptyUtf8.body,
  emptyUtf8Bytes: rEmptyUtf8.bytes,
  emptyB64: rEmptyB64.body,
  emptyB64Bytes: rEmptyB64.bytes,
  jsonVal: rJson.json().hello
});
`, srv.URL+"/exact", len(exactPayload),
			srv.URL+"/exact", len(exactPayload),
			srv.URL+"/large",
			srv.URL+"/chunked",
			srv.URL+"/chunked",
			srv.URL+"/empty",
			srv.URL+"/empty",
			srv.URL+"/json"),
	})
	if res.Error != "" {
		t.Fatalf("edge case fetches failed: %s", res.Error)
	}
	wantB64Len := base64.StdEncoding.EncodedLen(len(exactPayload))
	gotStr := fmt.Sprint(res.Result)
	for _, want := range []string{
		fmt.Sprintf(`"exactUtf8Len":%d`, len(exactPayload)),
		fmt.Sprintf(`"exactUtf8Bytes":%d`, len(exactPayload)),
		`"exactUtf8Trunc":false`,
		fmt.Sprintf(`"exactB64Len":%d`, wantB64Len),
		fmt.Sprintf(`"exactB64Bytes":%d`, len(exactPayload)),
		`"exactB64Trunc":false`,
		`"largeLen":1024`,
		`"largeBytes":1024`,
		`"largeTrunc":true`,
		fmt.Sprintf(`"chunkLen":%d`, len(chunkedPayload)),
		`"chunkTrunc":false`,
		`"chunkTruncLen":1500`,
		`"chunkTruncFlag":true`,
		`"emptyUtf8":""`,
		`"emptyUtf8Bytes":0`,
		`"emptyB64":""`,
		`"emptyB64Bytes":0`,
		`"jsonVal":"world"`,
	} {
		if !strings.Contains(gotStr, want) {
			t.Fatalf("missing %s in result: %s", want, gotStr)
		}
	}

	// Read quota error when remaining read budget is smaller than response body.
	ledger := newExecLedger()
	if err := ledger.recordReadBytes(maxReadBytesPerExec - 16); err != nil {
		t.Fatal(err)
	}
	sb := &sandbox{
		ctx:    context.Background(),
		root:   dir,
		ledger: ledger,
	}
	vm := goja.New()
	bindNetAPIs(vm, func() *sandbox { return sb }, true)
	_, err := vm.RunString(fmt.Sprintf(`net.fetch(%q)`, srv.URL+"/large"))
	if err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
		t.Fatalf("expected read quota exceeded error, got %v", err)
	}
	if rem := ledger.remainingReadBytes(); rem != 0 {
		t.Fatalf("expected remaining read quota to be 0 after overflow, got %d", rem)
	}
}

func TestNetFetchBase64AllocationRegression(t *testing.T) {
	dir := t.TempDir()
	payload := make([]byte, 256*1024)
	for i := range payload {
		payload[i] = byte(i % 256)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sized" {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		}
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

	measureAllocPerFetch := func(path string) uint64 {
		code := fmt.Sprintf(`net.fetch(%q, { encoding: "base64", maxBytes: %d }).bytes`, srv.URL+path, len(payload))
		// Warm up connection pool and caches.
		if res := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: code}); res.Error != "" {
			t.Fatalf("warmup %s failed: %s", path, res.Error)
		}
		const runs = 5
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for i := 0; i < runs; i++ {
			if res := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: code}); res.Error != "" {
				t.Fatalf("fetch %s failed: %s", path, res.Error)
			}
		}
		runtime.ReadMemStats(&after)
		return (after.TotalAlloc - before.TotalAlloc) / runs
	}

	// Pre-optimization baseline was ~1,925,000 B/op for a 256 KiB base64 payload.
	if got := measureAllocPerFetch("/sized"); got > 1_200_000 {
		t.Fatalf("sized 256 KiB base64 fetch allocated %d B/op, expected <= 1,200,000 B/op", got)
	}
	if got := measureAllocPerFetch("/chunked"); got > 1_500_000 {
		t.Fatalf("chunked 256 KiB base64 fetch allocated %d B/op, expected <= 1,500,000 B/op", got)
	}
}

func TestIsBlockedIP(t *testing.T) {
	if !isBlockedIP(netip.Addr{}) {
		t.Fatal("expected invalid zero netip.Addr to be blocked")
	}

	blocked := []string{
		"0.0.0.0",
		"0.0.0.1",
		"127.0.0.1",
		"10.0.0.1",
		"100.64.0.1",
		"169.254.169.254",
		"172.16.0.1",
		"192.168.1.1",
		"224.0.0.1",
		"255.255.255.255",
		"::",
		"::1",
		"::ffff:127.0.0.1",
		"::ffff:0.0.0.1",
		"::127.0.0.1",
		"::ffff:0:127.0.0.1",
		"64:ff9b::169.254.169.254",
		"64:ff9b:1::10.0.0.1",
		"2002:a9fe:a9fe::1",
		"2001::1",
		"2001:db8::1",
		"fec0::1",
		"fe80::1",
		"fe80::1%eth0",
		"2606:2800:220:1:248:1893:25c8:1946%eth0",
		"100::1",
		"fc00::1",
		"ff02::1",
	}
	for _, raw := range blocked {
		addr := netip.MustParseAddr(raw)
		if !isBlockedIP(addr) {
			t.Errorf("expected IP %s to be blocked", raw)
		}
	}

	allowed := []string{
		"93.184.216.34",
		"1.1.1.1",
		"2606:2800:220:1:248:1893:25c8:1946",
		"2001:4860:4860::8888",
	}
	for _, raw := range allowed {
		addr := netip.MustParseAddr(raw)
		if isBlockedIP(addr) {
			t.Errorf("expected public IP %s to be allowed", raw)
		}
	}
}

func TestNetFetchSSRFGuardBlocksSpecialAndTransitionPrefixes(t *testing.T) {
	dir := t.TempDir()
	hosts := []string{
		"169.254.169.254",
		"0.0.0.1",
		"64:ff9b::169.254.169.254",
		"64:ff9b:1::10.0.0.1",
		"2002:a9fe:a9fe::1",
		"::ffff:0:127.0.0.1",
		"::127.0.0.1",
		"2001::1",
		"2001:db8::1",
		"fec0::1",
		"100::1",
	}
	prev := setGlobalNetPolicy(&netPolicy{
		Enabled:    true,
		AllowHosts: hosts,
	})
	defer setGlobalNetPolicy(prev)

	for _, host := range hosts {
		target := "http://" + host + "/"
		if strings.Contains(host, ":") {
			target = "http://[" + host + "]/"
		}
		res := runCodeExec(ExecRequest{
			ReadOnly: true,
			Cwd:      dir,
			Code:     fmt.Sprintf(`net.fetch(%q, { timeoutMs: 250 })`, target),
		})
		if !strings.Contains(res.Error, "SSRF guard") {
			t.Errorf("expected SSRF guard error for %s, got err=%q res=%#v", target, res.Error, res.Result)
		}
}
}

func TestNetFetchStrictBodyValidation(t *testing.T) {
	dir := t.TempDir()

	var reqCount atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}

	prev := setGlobalNetPolicy(&netPolicy{
		Enabled:             true,
		AllowHosts:          []string{srvURL.Hostname()},
		allowPrivateForTest: true,
	})
	defer setGlobalNetPolicy(prev)

	invalidBodies := []struct {
		name string
		expr string
	}{
		{name: "plain_object", expr: `{ a: 1 }`},
		{name: "array", expr: `[1, 2]`},
		{name: "number", expr: `123`},
		{name: "boolean", expr: `true`},
		{name: "boxed_string", expr: `new String("hi")`},
	}

	for _, tc := range invalidBodies {
		t.Run(tc.name, func(t *testing.T) {
			before := reqCount.Load()
			res := runCodeExec(ExecRequest{
				Cwd: dir,
				Code: fmt.Sprintf(`
try {
  net.fetch(%q, { method: "POST", body: %s });
  "no-error";
} catch (e) {
  e.name + ": " + e.message;
}
`, srv.URL, tc.expr),
			})
			if res.Error != "" {
				t.Fatalf("unexpected script error: %s", res.Error)
			}
			got := fmt.Sprint(res.Result)
			if !strings.HasPrefix(got, "TypeError: ") || !strings.Contains(got, "body must be a string") || !strings.Contains(got, "JSON.stringify") {
				t.Fatalf("expected TypeError mentioning body string and JSON.stringify, got %q", got)
			}
			if reqCount.Load() != before {
				t.Fatalf("expected 0 outbound HTTP requests for invalid body %s, got %d", tc.name, reqCount.Load()-before)
			}
		})
	}

	// Valid bodies: undefined, null, empty string, and serialized JSON string.
	okRes := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: fmt.Sprintf(`
var r1 = net.fetch(%q, { method: "POST", body: undefined });
var r2 = net.fetch(%q, { method: "POST", body: null });
var r3 = net.fetch(%q, { method: "POST", body: "" });
var r4 = net.fetch(%q, { method: "POST", body: JSON.stringify({ a: 1 }) });
JSON.stringify([r1.body, r2.body, r3.body, r4.body]);
`, srv.URL, srv.URL, srv.URL, srv.URL),
	})
	if okRes.Error != "" {
		t.Fatalf("valid body fetches failed: %s", okRes.Error)
	}
	if okRes.Result != `["","","","{\"a\":1}"]` {
		t.Fatalf("unexpected valid body results: %#v", okRes.Result)
	}
	if reqCount.Load() != 4 {
		t.Fatalf("expected 4 outbound HTTP requests for valid bodies, got %d", reqCount.Load())
	}
}

func TestNetFetchStrictHeadersValidation(t *testing.T) {
	dir := t.TempDir()

	var reqCount atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(r.Header.Get("X-Test")))
	}))
	defer srv.Close()

	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}

	prev := setGlobalNetPolicy(&netPolicy{
		Enabled:             true,
		AllowHosts:          []string{srvURL.Hostname()},
		allowPrivateForTest: true,
	})
	defer setGlobalNetPolicy(prev)

	invalidHeaders := []struct {
		name        string
		expr        string
		wantSubstr  string
	}{
		{name: "array", expr: `[["X-Test", "1"]]`, wantSubstr: "headers must be a plain object"},
		{name: "string", expr: `"bad"`, wantSubstr: "headers must be a plain object"},
		{name: "number", expr: `42`, wantSubstr: "headers must be a plain object"},
		{name: "boolean", expr: `true`, wantSubstr: "headers must be a plain object"},
		{name: "function", expr: `function() {}`, wantSubstr: "headers must be a plain object"},
		{name: "empty_key", expr: `{ "": "1" }`, wantSubstr: "empty header name"},
		{name: "whitespace_key", expr: `{ "   ": "1" }`, wantSubstr: "empty header name"},
		{name: "value_undefined", expr: `{ "X-Test": undefined }`, wantSubstr: `net.fetch(url, opts?): opts.headers["X-Test"] must be a string`},
		{name: "value_null", expr: `{ "X-Test": null }`, wantSubstr: `net.fetch(url, opts?): opts.headers["X-Test"] must be a string`},
		{name: "value_object", expr: `{ "X-Test": { a: 1 } }`, wantSubstr: `net.fetch(url, opts?): opts.headers["X-Test"] must be a string`},
		{name: "value_array", expr: `{ "X-Test": ["a"] }`, wantSubstr: `net.fetch(url, opts?): opts.headers["X-Test"] must be a string`},
		{name: "value_number", expr: `{ "X-Test": 123 }`, wantSubstr: `net.fetch(url, opts?): opts.headers["X-Test"] must be a string`},
		{name: "value_boolean", expr: `{ "X-Test": true }`, wantSubstr: `net.fetch(url, opts?): opts.headers["X-Test"] must be a string`},
		{name: "value_boxed_string", expr: `{ "X-Test": new String("abc") }`, wantSubstr: `net.fetch(url, opts?): opts.headers["X-Test"] must be a string`},
	}

	for _, tc := range invalidHeaders {
		t.Run(tc.name, func(t *testing.T) {
			before := reqCount.Load()
			res := runCodeExec(ExecRequest{
				ReadOnly: true,
				Cwd:      dir,
				Code: fmt.Sprintf(`
try {
  net.fetch(%q, { headers: %s });
  "no-error";
} catch (e) {
  e.name + ": " + e.message;
}
`, srv.URL, tc.expr),
			})
			if res.Error != "" {
				t.Fatalf("unexpected script error: %s", res.Error)
			}
			got := fmt.Sprint(res.Result)
			if !strings.HasPrefix(got, "TypeError: ") || !strings.Contains(got, tc.wantSubstr) {
				t.Fatalf("expected TypeError containing %q, got %q", tc.wantSubstr, got)
			}
			if reqCount.Load() != before {
				t.Fatalf("expected 0 outbound HTTP requests for invalid headers %s, got %d", tc.name, reqCount.Load()-before)
			}
		})
	}

	// Valid headers: plain object, empty string value, Object.create(null), null, undefined.
	okRes := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: fmt.Sprintf(`
var hNullProto = Object.create(null);
hNullProto["X-Test"] = "proto-null";
var r1 = net.fetch(%q, { headers: { "X-Test": "plain" } });
var r2 = net.fetch(%q, { headers: { "X-Test": "" } });
var r3 = net.fetch(%q, { headers: hNullProto });
var r4 = net.fetch(%q, { headers: null });
var r5 = net.fetch(%q, { headers: undefined });
JSON.stringify([r1.body, r2.body, r3.body, r4.body, r5.body]);
`, srv.URL, srv.URL, srv.URL, srv.URL, srv.URL),
	})
	if okRes.Error != "" {
		t.Fatalf("valid header fetches failed: %s", okRes.Error)
	}
	if okRes.Result != `["plain","","proto-null","",""]` {
		t.Fatalf("unexpected valid header results: %#v", okRes.Result)
	}
	if reqCount.Load() != 5 {
		t.Fatalf("expected 5 outbound HTTP requests for valid headers, got %d", reqCount.Load())
	}
}

func TestNetFetchJSONNull(t *testing.T) {
	dir := t.TempDir()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/null":
			_, _ = w.Write([]byte("null"))
		case "/nested":
			_, _ = w.Write([]byte(`{"a":null,"b":[null,1]}`))
		case "/bad":
			_, _ = w.Write([]byte("{not-json"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}

	prev := setGlobalNetPolicy(&netPolicy{
		Enabled:             true,
		AllowHosts:          []string{srvURL.Hostname()},
		allowPrivateForTest: true,
	})
	defer setGlobalNetPolicy(prev)

	res := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: fmt.Sprintf(`
var v = net.fetch(%q).json();
var nested = net.fetch(%q).json();
var badErr = "";
try {
  net.fetch(%q).json();
} catch (e) {
  badErr = String(e);
}
JSON.stringify({
  isNull: v === null,
  isUndef: v === undefined,
  nestedNull: nested.a === null && nested.b[0] === null && nested.b[1] === 1,
  badErrOk: badErr.indexOf("net.fetch: json parse error") !== -1
});
`, srv.URL+"/null", srv.URL+"/nested", srv.URL+"/bad"),
	})
	if res.Error != "" {
		t.Fatalf("resp.json() test failed: %s", res.Error)
	}
	want := `{"isNull":true,"isUndef":false,"nestedNull":true,"badErrOk":true}`
	if res.Result != want {
		t.Fatalf("got %#v, want %s", res.Result, want)
	}
}

func TestNetFetchJSONProtoOwnProperty(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"__proto__":{"injected":123},"ok":true}`))
	}))
	defer srv.Close()

	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	prev := setGlobalNetPolicy(&netPolicy{
		Enabled:             true,
		AllowHosts:          []string{srvURL.Hostname()},
		allowPrivateForTest: true,
	})
	defer setGlobalNetPolicy(prev)

	res := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: fmt.Sprintf(`
var obj = net.fetch(%q).json();
JSON.stringify({
  sameProto: Object.getPrototypeOf(obj) === Object.prototype,
  ownProto: Object.prototype.hasOwnProperty.call(obj, "__proto__"),
  injectedUndef: obj.injected === undefined,
  nestedInjected: obj["__proto__"].injected,
  ok: obj.ok
});
`, srv.URL),
	})
	if res.Error != "" {
		t.Fatalf("net.fetch().json() __proto__ test failed: %s", res.Error)
	}
	want := `{"sameProto":true,"ownProto":true,"injectedUndef":true,"nestedInjected":123,"ok":true}`
	if res.Result != want {
		t.Fatalf("got %#v, want %s", res.Result, want)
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

func TestNetFetchTimeoutAliasValidation(t *testing.T) {
	dir := t.TempDir()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fast":
			_, _ = w.Write([]byte("ok"))
		case "/slow":
			select {
			case <-time.After(250 * time.Millisecond):
				_, _ = w.Write([]byte("slow-ok"))
			case <-r.Context().Done():
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	srvURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}

	prev := setGlobalNetPolicy(&netPolicy{
		Enabled:             true,
		AllowHosts:          []string{srvURL.Hostname()},
		allowPrivateForTest: true,
	})
	defer setGlobalNetPolicy(prev)

	// 1. timeout alias is accepted and clamped cleanly when exceeding maxNetTimeoutMs.
	resOK := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code: fmt.Sprintf(`({
			normal: net.fetch(%q, { timeout: 5000 }).body,
			clamped: net.fetch(%q, { timeout: 9999999 }).body,
			canonicalWinsFast: net.fetch(%q, { timeoutMs: 5000, timeout: 40 }).body,
		})`, srv.URL+"/fast", srv.URL+"/fast", srv.URL+"/slow"),
	})
	if resOK.Error != "" {
		t.Fatalf("expected timeout alias fetches to succeed, got: %s", resOK.Error)
	}
	m := resOK.Result.(map[string]any)
	if m["normal"] != "ok" || m["clamped"] != "ok" || m["canonicalWinsFast"] != "slow-ok" {
		t.Fatalf("unexpected fetch results: %#v", m)
	}

	// 2. timeout alias enforces request timeout on a slow endpoint.
	resSlow := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     fmt.Sprintf(`net.fetch(%q, { timeout: 50 })`, srv.URL+"/slow"),
	})
	if resSlow.Error == "" {
		t.Fatalf("expected net.fetch with { timeout: 50 } to time out, got result=%#v", resSlow.Result)
	}

	// 3. Canonical timeoutMs takes precedence over timeout when both are provided.
	resCanonicalTimeout := runCodeExec(ExecRequest{
		ReadOnly: true,
		Cwd:      dir,
		Code:     fmt.Sprintf(`net.fetch(%q, { timeoutMs: 50, timeout: 5000 })`, srv.URL+"/slow"),
	})
	if resCanonicalTimeout.Error == "" {
		t.Fatalf("expected { timeoutMs: 50, timeout: 5000 } to prefer timeoutMs and time out, got result=%#v", resCanonicalTimeout.Result)
	}

	// 4. Invalid timeout types throw TypeError both standalone and alongside valid timeoutMs.
	for _, tc := range []struct {
		name string
		code string
	}{
		{"timeout_string", fmt.Sprintf(`net.fetch(%q, { timeout: "5000" })`, srv.URL+"/fast")},
		{"timeout_zero", fmt.Sprintf(`net.fetch(%q, { timeout: 0 })`, srv.URL+"/fast")},
		{"timeout_neg", fmt.Sprintf(`net.fetch(%q, { timeout: -10 })`, srv.URL+"/fast")},
		{"timeoutMs_and_bad_timeout", fmt.Sprintf(`net.fetch(%q, { timeoutMs: 5000, timeout: "5000" })`, srv.URL+"/fast")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: tc.code})
			if !strings.Contains(r.Error, "TypeError") || !strings.Contains(r.Error, "timeout") {
				t.Fatalf("%s expected TypeError mentioning timeout, got: %q", tc.code, r.Error)
			}
		})
	}
}

type zeroThenDataReader struct {
	emptyReadsBeforeData int
	data                 []byte
	eofWithData          bool
	pos                  int
}

func (r *zeroThenDataReader) Read(p []byte) (int, error) {
	if r.emptyReadsBeforeData > 0 {
		r.emptyReadsBeforeData--
		return 0, nil
	}
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	if r.eofWithData && r.pos >= len(r.data) {
		return n, io.EOF
	}
	return n, nil
}

func TestNetBodyBufferSentinelAndSlabEdgeCases(t *testing.T) {
	t.Run("probeHasExtraByte retries on (0, nil) before EOF", func(t *testing.T) {
		r := &zeroThenDataReader{emptyReadsBeforeData: 3}
		hasMore, err := probeHasExtraByte(r)
		if err != nil || hasMore {
			t.Fatalf("got (hasMore=%v, err=%v), want (false, nil)", hasMore, err)
		}
	})

	t.Run("probeHasExtraByte retries on (0, nil) before extra byte with EOF", func(t *testing.T) {
		r := &zeroThenDataReader{emptyReadsBeforeData: 3, data: []byte{'x'}, eofWithData: true}
		hasMore, err := probeHasExtraByte(r)
		if err != nil || !hasMore {
			t.Fatalf("got (hasMore=%v, err=%v), want (true, nil)", hasMore, err)
		}
	})

	t.Run("under-reported Content-Length falls back to pooled slabs and detects truncation", func(t *testing.T) {
		payload := make([]byte, 40*1024)
		for i := range payload {
			payload[i] = byte((i * 7) % 251)
		}
		const limit = 36 * 1024
		var buf netBodyBuffer
		defer buf.Release()
		hasMore, err := buf.readFrom(bytes.NewReader(payload), limit, 128, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !hasMore {
			t.Fatal("expected hasMore=true when under-reported body exceeds limit")
		}
		got := buf.Bytes()
		if !bytes.Equal(got, payload[:limit]) {
			t.Fatalf("payload mismatch: got %d bytes, want %d", len(got), limit)
		}
	})
}

func TestNetFetchBase64MultiSlabEncoding(t *testing.T) {
	// Test direct chunk encoder across non-multiple-of-3 splits.
	sizes := []int{0, 1, 2, 3, 4, 5, 32767, 32768, 32769, 65535, 65536, 65537, 100000}
	for _, sz := range sizes {
		payload := make([]byte, sz)
		for i := range payload {
			payload[i] = byte((i*31 + 17) & 0xff)
		}
		want := base64.StdEncoding.EncodeToString(payload)

		// 1. Via netBodyBuffer slab reader (preferDirect=false, chunked).
		var buf netBodyBuffer
		hasMore, err := buf.readFrom(bytes.NewReader(payload), int64(sz)+1024, -1, false)
		if err != nil || hasMore {
			buf.Release()
			t.Fatalf("size=%d readFrom: hasMore=%v err=%v", sz, hasMore, err)
		}
		got := string(buf.EncodeBase64())
		buf.Release()
		if got != want {
			t.Fatalf("size=%d netBodyBuffer.EncodeBase64 mismatch (got len %d, want len %d)", sz, len(got), len(want))
		}

		// 2. Via encodeBase64Chunks with non-multiple-of-3 chunk splits (1, 2, 5, 32767, 32768, 32769).
		splitPattern := []int{1, 2, 5, 32767, 32768, 32769}
		var chunks [][]byte
		for pos, idx := 0, 0; pos < len(payload); idx++ {
			step := splitPattern[idx%len(splitPattern)]
			end := min(pos+step, len(payload))
			chunks = append(chunks, payload[pos:end])
			pos = end
		}
		gotSplit := string(encodeBase64Chunks(chunks, len(payload)))
		if gotSplit != want {
			t.Fatalf("size=%d encodeBase64Chunks mismatch", sz)
		}
	}
}

func TestNetFetchExactMaxBytesBoundaries(t *testing.T) {
	dir := t.TempDir()
	const maxBytes = 64 * 1024 // 2 exact 32 KiB slabs

	makePayload := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte('a' + (i % 26))
		}
		return b
	}

	payloads := map[string][]byte{
		"minus1": makePayload(maxBytes - 1),
		"exact":  makePayload(maxBytes),
		"plus1":  makePayload(maxBytes + 1),
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("size")
		mode := r.URL.Query().Get("mode")
		data, ok := payloads[key]
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if mode == "cl" {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			_, _ = w.Write(data)
			return
		}
		// Chunked response flushed in non-aligned pieces.
		flusher, _ := w.(http.Flusher)
		for pos := 0; pos < len(data); {
			end := min(pos+4093, len(data))
			_, _ = w.Write(data[pos:end])
			if flusher != nil {
				flusher.Flush()
			}
			pos = end
		}
	}))
	defer srv.Close()

	srvURL, _ := url.Parse(srv.URL)
	prev := setGlobalNetPolicy(&netPolicy{
		Enabled:             true,
		AllowHosts:          []string{srvURL.Hostname()},
		allowPrivateForTest: true,
	})
	defer setGlobalNetPolicy(prev)

	for _, mode := range []string{"chunked", "cl"} {
		for _, enc := range []string{"utf8", "base64"} {
			for _, tc := range []struct {
				key       string
				wantBytes int
				wantTrunc bool
			}{
				{"minus1", maxBytes - 1, false},
				{"exact", maxBytes, false},
				{"plus1", maxBytes, true},
			} {
				name := fmt.Sprintf("%s_%s_%s", mode, enc, tc.key)
				t.Run(name, func(t *testing.T) {
					target := fmt.Sprintf("%s/?size=%s&mode=%s", srv.URL, tc.key, mode)
					code := fmt.Sprintf(`
						var r = net.fetch(%q, { maxBytes: %d, encoding: %q });
						({ bytes: r.bytes, truncated: r.truncated, body: r.body });
					`, target, maxBytes, enc)
					res := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: code})
					if res.Error != "" {
						t.Fatalf("unexpected error: %s", res.Error)
					}
					m := res.Result.(map[string]any)
					if gotBytes := m["bytes"].(int64); int(gotBytes) != tc.wantBytes {
						t.Fatalf("bytes=%d, want %d", gotBytes, tc.wantBytes)
					}
					if gotTrunc := m["truncated"].(bool); gotTrunc != tc.wantTrunc {
						t.Fatalf("truncated=%v, want %v", gotTrunc, tc.wantTrunc)
					}
					wantRaw := payloads[tc.key][:tc.wantBytes]
					wantBody := string(wantRaw)
					if enc == "base64" {
						wantBody = base64.StdEncoding.EncodeToString(wantRaw)
					}
					if gotBody := m["body"].(string); gotBody != wantBody {
						t.Fatalf("body mismatch: got len %d, want len %d", len(gotBody), len(wantBody))
					}
				})
			}
		}
	}
}

func TestNetFetchQuotaOverflowAndMidStreamPartialCharge(t *testing.T) {
	dir := t.TempDir()
	const partialChunk = "partial-chunk-bytes-before-drop"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/chunked-100":
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write(bytes.Repeat([]byte("q"), 100))
			if flusher != nil {
				flusher.Flush()
			}
		case "/cl-100":
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write(bytes.Repeat([]byte("q"), 100))
		case "/mid-stream-error":
			hj, ok := w.(http.Hijacker)
			if !ok {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			// Send valid chunked response header + first chunk, then abruptly close TCP conn without 0-length terminator.
			_, _ = fmt.Fprintf(rw, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", len(partialChunk), partialChunk)
			_ = rw.Flush()
			_ = conn.Close()
		}
	}))
	defer srv.Close()

	srvURL, _ := url.Parse(srv.URL)
	prev := setGlobalNetPolicy(&netPolicy{
		Enabled:             true,
		AllowHosts:          []string{srvURL.Hostname()},
		allowPrivateForTest: true,
	})
	defer setGlobalNetPolicy(prev)

	// 1. remaining < maxBytes triggers read quota error for both chunked and Content-Length, in UTF-8 and base64.
	for _, path := range []string{"/chunked-100", "/cl-100"} {
		for _, enc := range []string{"utf8", "base64"} {
			t.Run("quota_overflow_"+path[1:]+"_"+enc, func(t *testing.T) {
				ledger := newExecLedger()
				if err := ledger.recordReadBytes(maxReadBytesPerExec - 50); err != nil {
					t.Fatal(err)
				}
				sb := &sandbox{ctx: context.Background(), root: dir, ledger: ledger}
				vm := goja.New()
				bindNetAPIs(vm, func() *sandbox { return sb }, true)
				_, err := vm.RunString(fmt.Sprintf(`net.fetch(%q, { maxBytes: 80, encoding: %q })`, srv.URL+path, enc))
				if err == nil || !strings.Contains(err.Error(), "file read byte quota exceeded") {
					t.Fatalf("expected read quota exceeded error, got %v", err)
				}
			})
		}
	}

	// 2. maxBytes <= remaining truncates cleanly and charges maxBytes.
	t.Run("maxBytes_le_remaining_truncates", func(t *testing.T) {
		ledger := newExecLedger()
		if err := ledger.recordReadBytes(maxReadBytesPerExec - 60); err != nil {
			t.Fatal(err)
		}
		sb := &sandbox{ctx: context.Background(), root: dir, ledger: ledger}
		vm := goja.New()
		bindNetAPIs(vm, func() *sandbox { return sb }, true)
		val, err := vm.RunString(fmt.Sprintf(`net.fetch(%q, { maxBytes: 60 })`, srv.URL+"/chunked-100"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		m := val.Export().(map[string]any)
		if m["truncated"] != true || m["bytes"] != 60 {
			t.Fatalf("expected truncated=true bytes=60, got %#v", m)
		}
		if rem := ledger.remainingReadBytes(); rem != 0 {
			t.Fatalf("expected remaining=0 after charging 60 bytes, got %d", rem)
		}
	})

	// 3. Mid-stream read error still charges partial bytes read before disconnect.
	t.Run("mid_stream_error_charges_partial_bytes", func(t *testing.T) {
		ledger := newExecLedger()
		sb := &sandbox{ctx: context.Background(), root: dir, ledger: ledger}
		vm := goja.New()
		bindNetAPIs(vm, func() *sandbox { return sb }, true)
		_, err := vm.RunString(fmt.Sprintf(`net.fetch(%q, { maxBytes: 4096 })`, srv.URL+"/mid-stream-error"))
		if err == nil {
			t.Fatal("expected mid-stream EOF error, got nil")
		}
		charged := maxReadBytesPerExec - ledger.remainingReadBytes()
		if charged != int64(len(partialChunk)) {
			t.Fatalf("expected %d partial bytes charged on mid-stream error, got %d", len(partialChunk), charged)
		}
	})
}

func TestNetFetchConcurrentSlabPoolSafety(t *testing.T) {
	dir := t.TempDir()
	const workers = 8
	const payloadSize = 70 * 1024 // > 2 slabs

	payloads := make([][]byte, workers)
	for i := range payloads {
		b := make([]byte, payloadSize)
		ch := byte('A' + i)
		for j := range b {
			b[j] = ch
		}
		payloads[i] = b
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx, err := strconv.Atoi(r.URL.Query().Get("i"))
		if err != nil || idx < 0 || idx >= workers {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		flusher, _ := w.(http.Flusher)
		data := payloads[idx]
		for pos := 0; pos < len(data); pos += 16384 {
			end := min(pos+16384, len(data))
			_, _ = w.Write(data[pos:end])
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	srvURL, _ := url.Parse(srv.URL)
	prev := setGlobalNetPolicy(&netPolicy{
		Enabled:             true,
		AllowHosts:          []string{srvURL.Hostname()},
		allowPrivateForTest: true,
	})
	defer setGlobalNetPolicy(prev)

	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)
	for i := 0; i < workers; i++ {
		for _, enc := range []string{"utf8", "base64"} {
			wg.Add(1)
			go func(idx int, encoding string) {
				defer wg.Done()
				target := fmt.Sprintf("%s/?i=%d", srv.URL, idx)
				code := fmt.Sprintf(`net.fetch(%q, { encoding: %q, maxBytes: %d }).body`, target, encoding, payloadSize)
				res := runCodeExec(ExecRequest{ReadOnly: true, Cwd: dir, Code: code})
				if res.Error != "" {
					errCh <- fmt.Errorf("worker %d (%s): %s", idx, encoding, res.Error)
					return
				}
				got := res.Result.(string)
				want := string(payloads[idx])
				if encoding == "base64" {
					want = base64.StdEncoding.EncodeToString(payloads[idx])
				}
				if got != want {
					errCh <- fmt.Errorf("worker %d (%s): body corrupted (len=%d want=%d)", idx, encoding, len(got), len(want))
				}
			}(i, enc)
		}
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

// doublingReadBoundedLegacy mirrors the pre-slab doubling reader for controlled A/B benchmarking.
func doublingReadBoundedLegacy(r io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		return nil, nil
	}
	initCap := min(int64(512), limit)
	buf := make([]byte, 0, initCap)
	for int64(len(buf)) < limit {
		if len(buf) == cap(buf) {
			nextCap := int64(cap(buf)) * 2
			if nextCap < 512 {
				nextCap = 512
			}
			if nextCap > limit {
				nextCap = limit
			}
			grown := make([]byte, len(buf), nextCap)
			copy(grown, buf)
			buf = grown
		}
		end := min(cap(buf), int(limit))
		n, err := r.Read(buf[len(buf):end])
		buf = buf[:len(buf)+n]
		if err != nil {
			if errors.Is(err, io.EOF) {
				return buf, nil
			}
			return buf, err
		}
	}
	return buf, nil
}

func BenchmarkChunkedReadSlabVsDoubling(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{"64KiB", 64 * 1024},
		{"256KiB", 256 * 1024},
		{"2MiB", 2 * 1024 * 1024},
	} {
		payload := make([]byte, tc.size)
		for i := range payload {
			payload[i] = byte(i)
		}
		limit := int64(tc.size)

		b.Run(tc.name+"/doubling_utf8", func(b *testing.B) {
			var r bytes.Reader
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				r.Reset(payload)
				got, err := doublingReadBoundedLegacy(&r, limit+1)
				if err != nil || len(got) != tc.size {
					b.Fatalf("len=%d err=%v", len(got), err)
				}
			}
		})

		b.Run(tc.name+"/slab_utf8", func(b *testing.B) {
			var r bytes.Reader
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				r.Reset(payload)
				var buf netBodyBuffer
				hasMore, err := buf.readFrom(&r, limit, -1, true)
				got := buf.Bytes()
				buf.Release()
				if err != nil || hasMore || len(got) != tc.size {
					b.Fatalf("len=%d hasMore=%v err=%v", len(got), hasMore, err)
				}
			}
		})

		b.Run(tc.name+"/slab_base64", func(b *testing.B) {
			var r bytes.Reader
			wantLen := base64.StdEncoding.EncodedLen(tc.size)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				r.Reset(payload)
				var buf netBodyBuffer
				hasMore, err := buf.readFrom(&r, limit, -1, false)
				got := buf.EncodeBase64()
				buf.Release()
				if err != nil || hasMore || len(got) != wantLen {
					b.Fatalf("len=%d hasMore=%v err=%v", len(got), hasMore, err)
				}
			}
		})
	}
}
