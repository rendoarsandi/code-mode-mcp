package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
)

const (
	defaultNetTimeoutMs    = 10000
	maxNetTimeoutMs        = 30000
	defaultNetMaxBytes     = 256 * 1024
	hardNetMaxBytes        = 2 * 1024 * 1024
	maxNetRedirects        = 5
	maxNetBodyReqBytes     = 512 * 1024
	netMaxIdleConns        = 32
	netMaxIdleConnsPerHost = 8
	netIdleConnTimeout     = 30 * time.Second
	netTLSHandshakeTimeout = 10 * time.Second
	netDialKeepAlive       = 30 * time.Second
)

var blockedNetPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this network" (RFC 1122 / RFC 6890)
	netip.MustParsePrefix("100.64.0.0/10"),   // CGNAT
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved / broadcast
	netip.MustParsePrefix("::/96"),           // deprecated IPv4-compatible IPv6
	netip.MustParsePrefix("::ffff:0:0:0/96"), // SIIT IPv4-translated (RFC 2765)
	netip.MustParsePrefix("64:ff9b::/96"),    // NAT64 well-known prefix (RFC 6052)
	netip.MustParsePrefix("64:ff9b:1::/48"),  // NAT64 local-use prefix (RFC 8215)
	netip.MustParsePrefix("100::/64"),        // discard-only (RFC 6666)
	netip.MustParsePrefix("2001::/23"),       // IETF protocol assignments (incl. Teredo 2001::/32)
	netip.MustParsePrefix("2001:db8::/32"),   // documentation (RFC 3849)
	netip.MustParsePrefix("2002::/16"),       // 6to4 (RFC 3056)
	netip.MustParsePrefix("fec0::/10"),       // deprecated site-local (RFC 3879)
}

type netPolicy struct {
	Enabled                bool
	AllowHosts             []string
	allowPrivateForTest    bool
	tlsClientConfigForTest *tls.Config

	transportMu sync.Mutex
	transport   atomic.Pointer[http.Transport]
}

var globalNetPolicy atomic.Pointer[netPolicy]

func setGlobalNetPolicy(p *netPolicy) *netPolicy {
	prev := globalNetPolicy.Swap(p)
	if prev != nil && prev != p {
		prev.closeIdleConnections()
	}
	return prev
}

func getGlobalNetPolicy() *netPolicy {
	return globalNetPolicy.Load()
}

func closeGlobalNetPolicy() {
	if prev := globalNetPolicy.Swap(nil); prev != nil {
		prev.closeIdleConnections()
	}
}

func (p *netPolicy) getTransport() *http.Transport {
	if tr := p.transport.Load(); tr != nil {
		return tr
	}
	p.transportMu.Lock()
	defer p.transportMu.Unlock()
	if tr := p.transport.Load(); tr != nil {
		return tr
	}
	tr := p.newTransport()
	p.transport.Store(tr)
	return tr
}

func (p *netPolicy) closeIdleConnections() {
	if p == nil {
		return
	}
	p.transportMu.Lock()
	tr := p.transport.Load()
	p.transportMu.Unlock()
	if tr != nil {
		tr.CloseIdleConnections()
	}
}

func (p *netPolicy) newTransport() *http.Transport {
	dialer := &net.Dialer{
		Timeout:   time.Duration(maxNetTimeoutMs) * time.Millisecond,
		KeepAlive: netDialKeepAlive,
	}
	lookup := net.DefaultResolver
	var tlsCfg *tls.Config
	if p.tlsClientConfigForTest != nil {
		tlsCfg = p.tlsClientConfigForTest.Clone()
	}
	return &http.Transport{
		Proxy:                 nil, // prevent HTTP_PROXY/HTTPS_PROXY SSRF bypass
		DisableKeepAlives:     false,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          netMaxIdleConns,
		MaxIdleConnsPerHost:   netMaxIdleConnsPerHost,
		IdleConnTimeout:       netIdleConnTimeout,
		TLSHandshakeTimeout:   netTLSHandshakeTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig:       tlsCfg,
		DialContext: func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("invalid dial address %q: %w", addr, err)
			}
			if !isHostAllowed(host, p.AllowHosts) {
				return nil, fmt.Errorf("dial host %q denied by allowlist", host)
			}
			if p.allowPrivateForTest {
				return dialer.DialContext(dialCtx, network, addr)
			}
			var addrs []netip.Addr
			if parsed, parseErr := netip.ParseAddr(strings.Trim(host, "[]")); parseErr == nil {
				addrs = []netip.Addr{parsed}
			} else {
				addrs, err = lookup.LookupNetIP(dialCtx, "ip", host)
				if err != nil {
					return nil, fmt.Errorf("DNS lookup failed for %q: %w", host, err)
				}
			}
			if len(addrs) == 0 {
				return nil, fmt.Errorf("no IP addresses resolved for %q", host)
			}
			for _, a := range addrs {
				if isBlockedIP(a) {
					return nil, fmt.Errorf("blocked IP %s for host %q (SSRF guard)", a.Unmap().String(), host)
				}
			}
			selected := addrs[0].Unmap()
			return dialer.DialContext(dialCtx, network, net.JoinHostPort(selected.String(), port))
		},
	}
}

func parseFetchAllowHosts(raw string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, part := range strings.Split(raw, ",") {
		h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(part), "."))
		h = strings.TrimPrefix(h, "https://")
		h = strings.TrimPrefix(h, "http://")
		if idx := strings.IndexAny(h, "/?#"); idx >= 0 {
			h = h[:idx]
		}
		if hostOnly, _, err := net.SplitHostPort(h); err == nil {
			h = hostOnly
		}
		h = strings.Trim(strings.TrimSuffix(h, "."), "[]")
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	return out
}

func isHostAllowed(host string, allowHosts []string) bool {
	clean := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	clean = strings.Trim(clean, "[]")
	if clean == "" || len(allowHosts) == 0 {
		return false
	}
	for _, pattern := range allowHosts {
		if pattern == clean {
			return true
		}
		if strings.HasPrefix(pattern, "*.") {
			suffix := pattern[1:] // ".example.com"
			if strings.HasSuffix(clean, suffix) && len(clean) > len(suffix) {
				return true
			}
		}
	}
	return false
}

func isBlockedIP(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() || !addr.IsGlobalUnicast() {
		return true
	}
	for _, p := range blockedNetPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func validateFetchURL(rawURL string, policy *netPolicy) (*url.URL, error) {
	if policy == nil || !policy.Enabled {
		return nil, errors.New("net.fetch is disabled (start server with -allow-fetch and -fetch-allow-hosts)")
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", sanitizeNetError(err))
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported URL scheme %q (only http/https allowed)", u.Scheme)
	}
	if u.User != nil {
		return nil, errors.New("URLs with embedded userinfo are not allowed")
	}
	host := u.Hostname()
	if host == "" {
		return nil, errors.New("URL host is required")
	}
	if !isHostAllowed(host, policy.AllowHosts) {
		if len(policy.AllowHosts) == 0 {
			return nil, fmt.Errorf("host %q denied: no allowlist configured (-fetch-allow-hosts or CODE_MODE_FETCH_ALLOW_HOSTS)", host)
		}
		return nil, fmt.Errorf("host %q is not in allowlist", host)
	}
	return u, nil
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil || a.Scheme == "" || b.Scheme == "" {
		return false
	}
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	hostA := strings.ToLower(strings.TrimSuffix(a.Hostname(), "."))
	hostB := strings.ToLower(strings.TrimSuffix(b.Hostname(), "."))
	if hostA == "" || hostA != hostB {
		return false
	}
	return effectivePort(a) == effectivePort(b)
}

func isSensitiveRedirectHeader(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, token := range []string{
		"auth",
		"cookie",
		"token",
		"key",
		"secret",
		"session",
		"credential",
		"password",
		"passwd",
		"jwt",
		"bearer",
	} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

func stripSensitiveRedirectHeaders(h http.Header) {
	for k := range h {
		if isSensitiveRedirectHeader(k) {
			delete(h, k)
		}
	}
}

func buildSafeHTTPClient(policy *netPolicy, timeout time.Duration) *http.Client {
	if policy == nil {
		policy = &netPolicy{}
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: policy.getTransport(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxNetRedirects {
				return fmt.Errorf("too many redirects (max %d)", maxNetRedirects)
			}
			if _, err := validateFetchURL(req.URL.String(), policy); err != nil {
				return fmt.Errorf("redirect blocked: %w", err)
			}
			for _, v := range via {
				if v != nil && v.URL != nil && strings.EqualFold(v.URL.Scheme, "https") && strings.EqualFold(req.URL.Scheme, "http") {
					return errors.New("redirect blocked: HTTPS to HTTP downgrade not allowed")
				}
			}
			crossOrigin := false
			for _, v := range via {
				if v == nil || !sameOrigin(v.URL, req.URL) {
					crossOrigin = true
					break
				}
			}
			if crossOrigin {
				stripSensitiveRedirectHeaders(req.Header)
			}
			return nil
		},
	}
}

func bindNetAPIs(vm *goja.Runtime, getSB func() *sandbox, readOnly bool) {
	policy := getGlobalNetPolicy()
	if policy == nil || !policy.Enabled {
		_ = vm.Set("net", goja.Undefined())
		return
	}
	desc := newHostAPIDescriptor(
		hostAPIMethodEntry{"fetch", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
			return netFetch(vm, getSB(), policy, readOnly, call)
		}},
	)
	_ = vm.Set("net", newLazyHostAPI(vm, getSB, desc))
}

func sanitizeNetError(err error) error {
	for cur := err; cur != nil; {
		var urlErr *url.Error
		if !errors.As(cur, &urlErr) {
			break
		}
		urlErr.URL = sanitizeAuditURL(urlErr.URL)
		cur = urlErr.Err
	}
	return err
}

func readBoundedResponseBody(r io.Reader, limit, contentLength int64) ([]byte, error) {
	if limit <= 0 {
		return nil, nil
	}
	var initCap int64
	if contentLength > 0 {
		if contentLength >= limit {
			initCap = limit
		} else {
			initCap = contentLength + 1
		}
	} else {
		initCap = min(int64(512), limit)
	}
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
		end := cap(buf)
		if int64(end) > limit {
			end = int(limit)
		}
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

func netFetch(vm *goja.Runtime, sb *sandbox, policy *netPolicy, readOnly bool, call goja.FunctionCall) goja.Value {
	const sig = "net.fetch(url, opts?)"
	rawURL := requireJSTrimmedStringArg(vm, call, 0, sig, "url")
	u, err := validateFetchURL(rawURL, policy)
	if err != nil {
		panic(vm.NewGoError(sanitizeNetError(err)))
	}
	method := http.MethodGet
	headers := make(map[string]string)
	reqBody := ""
	timeoutMs := defaultNetTimeoutMs
	maxBytes := defaultNetMaxBytes
	encoding := "utf8"

	if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
		obj, ok := isJSPlainObject(call.Arguments[1])
		if !ok {
			panic(vm.NewTypeError(sig + ": opts must be a plain object"))
		}
		o := jsOpts{obj}
		o.rejectUnknown(vm, sig, "method", "timeoutMs", "timeout", "maxBytes", "encoding", "body", "headers")
		if m, ok := o.optString(vm, "method", sig); ok {
			method = strings.ToUpper(strings.TrimSpace(m))
		}
		timeoutMsOpt, hasTimeoutMs := o.optPosInt(vm, "timeoutMs", sig)
		timeoutOpt, hasTimeout := o.optPosInt(vm, "timeout", sig)
		if hasTimeoutMs {
			timeoutMs = timeoutMsOpt
		} else if hasTimeout {
			timeoutMs = timeoutOpt
		}
		if maxBytesOpt, ok := o.optPosInt(vm, "maxBytes", sig); ok {
			maxBytes = maxBytesOpt
		}
		if enc, ok := o.optString(vm, "encoding", sig); ok {
			encoding = strings.ToLower(strings.TrimSpace(enc))
		}
		if bv, ok := o.get("body"); ok {
			if _, isObj := bv.(*goja.Object); isObj {
				panic(vm.NewTypeError(sig + ": opts.body must be a string (use JSON.stringify(...) for objects)"))
			}
			b, ok := bv.Export().(string)
			if !ok {
				panic(vm.NewTypeError(sig + ": opts.body must be a string (use JSON.stringify(...) for objects)"))
			}
			reqBody = b
		}
		if hv, ok := o.get("headers"); ok {
			hobj, ok := hv.(*goja.Object)
			if !ok || hobj.ClassName() != "Object" {
				panic(vm.NewTypeError(sig + ": opts.headers must be a plain object"))
			}
			for _, k := range hobj.Keys() {
				if strings.TrimSpace(k) == "" {
					panic(vm.NewTypeError(sig + ": opts.headers contains an empty header name"))
				}
				v, ok := asJSString(hobj.Get(k))
				if !ok {
					panic(vm.NewTypeError(fmt.Sprintf("%s: opts.headers[%q] must be a string", sig, k)))
				}
				headers[k] = v
			}
		}
	}

	switch method {
	case http.MethodGet, http.MethodHead:
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		if readOnly || sb.dryRun {
			panic(vm.NewGoError(fmt.Errorf("net.fetch: HTTP %s is not allowed in read-only or dryRun mode", method)))
		}
	default:
		panic(vm.NewGoError(fmt.Errorf("net.fetch: unsupported HTTP method %q", method)))
	}

	if encoding != "utf8" && encoding != "base64" {
		panic(vm.NewGoError(fmt.Errorf("net.fetch: unsupported encoding %q (utf8|base64)", encoding)))
	}
	if len(reqBody) > maxNetBodyReqBytes {
		panic(vm.NewGoError(fmt.Errorf("net.fetch: request body exceeds %d bytes", maxNetBodyReqBytes)))
	}
	timeoutMs = min(timeoutMs, maxNetTimeoutMs)
	maxBytes = min(maxBytes, hardNetMaxBytes)

	var bodyReader io.Reader
	if reqBody != "" {
		bodyReader = strings.NewReader(reqBody)
	}
	httpReq, err := http.NewRequestWithContext(sb.ctx, method, u.String(), bodyReader)
	if err != nil {
		panic(vm.NewGoError(sanitizeNetError(err)))
	}
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}
	if httpReq.Header.Get("User-Agent") == "" {
		httpReq.Header.Set("User-Agent", "code-mode-mcp/"+serverVersion)
	}

	remaining := sb.remainingReadQuota()
	if remaining <= 0 {
		panic(vm.NewGoError(readQuotaExceededError()))
	}
	if err := sb.ledger.checkNetQuota(1); err != nil {
		panic(vm.NewGoError(err))
	}

	client := buildSafeHTTPClient(policy, time.Duration(timeoutMs)*time.Millisecond)
	t0 := time.Now()
	resp, err := client.Do(httpReq)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		err = sanitizeNetError(err)
		dur := time.Since(t0).Milliseconds()
		auditURL := u.String()
		if resp != nil && resp.Request != nil && resp.Request.URL != nil {
			auditURL = resp.Request.URL.String()
		}
		sb.recordAuditNetEvent(auditNetEvent{Method: method, URL: auditURL, DurationMs: dur, Error: err.Error()})
		panic(vm.NewGoError(err))
	}
	defer resp.Body.Close()
	finalURL := ""
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	} else {
		finalURL = u.String()
	}
	readLimit := min(int64(maxBytes), remaining)
	raw, err := readBoundedResponseBody(resp.Body, readLimit+1, resp.ContentLength)
	if err != nil {
		_ = sb.chargeReadQuota(int64(len(raw)))
		err = sanitizeNetError(err)
		dur := time.Since(t0).Milliseconds()
		sb.recordAuditNetEvent(auditNetEvent{Method: method, URL: finalURL, Status: resp.StatusCode, DurationMs: dur, Error: err.Error()})
		panic(vm.NewGoError(err))
	}
	truncated := len(raw) > maxBytes
	if truncated {
		raw = raw[:maxBytes]
	}
	if qErr := sb.chargeReadQuota(int64(len(raw))); qErr != nil {
		dur := time.Since(t0).Milliseconds()
		sb.recordAuditNetEvent(auditNetEvent{Method: method, URL: finalURL, Status: resp.StatusCode, Bytes: len(raw), DurationMs: dur, Error: qErr.Error()})
		panic(vm.NewGoError(qErr))
	}
	dur := time.Since(t0).Milliseconds()
	sb.recordAuditNetEvent(auditNetEvent{Method: method, URL: finalURL, Status: resp.StatusCode, Bytes: len(raw), DurationMs: dur})

	respHeaders := make(map[string]string, len(resp.Header))
	for k, vs := range resp.Header {
		respHeaders[k] = strings.Join(vs, ", ")
	}
	rawLen := len(raw)
	var bodyStr string
	var jsonFn func() goja.Value
	if encoding == "base64" {
		if rawLen > 0 {
			encoded := make([]byte, base64.StdEncoding.EncodedLen(rawLen))
			base64.StdEncoding.Encode(encoded, raw)
			bodyStr = bytesToReadOnlyString(encoded)
		}
		jsonFn = func() goja.Value {
			panic(vm.NewGoError(errors.New("net.fetch: json() requires utf8 encoding")))
		}
	} else {
		bodyStr = bytesToReadOnlyString(raw)
		jsonFn = func() goja.Value {
			val, err := decodeJSONToJSValue(vm, raw)
			if err != nil {
				panic(vm.NewGoError(fmt.Errorf("net.fetch: json parse error: %w", err)))
			}
			return val
		}
	}

	return vm.ToValue(map[string]any{
		"ok":         resp.StatusCode >= 200 && resp.StatusCode < 300,
		"status":     resp.StatusCode,
		"statusText": resp.Status,
		"url":        finalURL,
		"method":     method,
		"headers":    respHeaders,
		"body":       bodyStr,
		"truncated":  truncated,
		"bytes":      rawLen,
		"durationMs": dur,
		"json":       jsonFn,
	})
}
