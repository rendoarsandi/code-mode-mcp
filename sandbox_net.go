package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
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
	netip.MustParsePrefix("100.64.0.0/10"),   // CGNAT
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved / broadcast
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
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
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
	_ = vm.Set("net", map[string]any{
		"fetch": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			return netFetch(vm, sb, policy, readOnly, call)
		},
	})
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

type netFetchOpts struct {
	url      *url.URL
	method   string
	headers  map[string]string
	body     string
	timeout  time.Duration
	maxBytes int
	encoding string
}

type netFetchResult struct {
	statusCode int
	status     string
	finalURL   string
	headers    http.Header
	body       []byte
	truncated  bool
	durationMs int64
}

func parseNetFetchOpts(vm *goja.Runtime, sb *sandbox, policy *netPolicy, readOnly bool, call goja.FunctionCall) netFetchOpts {
	const sig = "net.fetch(url, opts?)"
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError(sig + " requires url"))
	}
	rawURL := strings.TrimSpace(call.Arguments[0].String())
	u, err := validateFetchURL(rawURL, policy)
	if err != nil {
		panic(vm.NewGoError(sanitizeNetError(err)))
	}
	method := http.MethodGet
	var headers map[string]string
	reqBody := ""
	timeoutMs := defaultNetTimeoutMs
	maxBytes := defaultNetMaxBytes
	encoding := "utf8"

	if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
		obj, ok := call.Arguments[1].(*goja.Object)
		if !ok {
			panic(vm.NewTypeError(sig + ": opts must be an object"))
		}
		o := jsOpts{obj}
		if m, ok := o.optString("method"); ok {
			method = strings.ToUpper(strings.TrimSpace(m))
		}
		if timeoutMsOpt, ok := o.optPosInt("timeoutMs"); ok {
			timeoutMs = timeoutMsOpt
		}
		if maxBytesOpt, ok := o.optPosInt("maxBytes"); ok {
			maxBytes = maxBytesOpt
		}
		if enc, ok := o.optString("encoding"); ok {
			encoding = strings.ToLower(strings.TrimSpace(enc))
		}
		if b, ok := o.optString("body"); ok {
			reqBody = b
		}
		if hv, ok := o.get("headers"); ok && !goja.IsUndefined(hv) && !goja.IsNull(hv) {
			if hobj, ok := hv.(*goja.Object); ok {
				keys := hobj.Keys()
				headers = make(map[string]string, len(keys))
				for _, k := range keys {
					headers[k] = formatJSVal(hobj.Get(k))
				}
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

	return netFetchOpts{
		url:      u,
		method:   method,
		headers:  headers,
		body:     reqBody,
		timeout:  time.Duration(timeoutMs) * time.Millisecond,
		maxBytes: maxBytes,
		encoding: encoding,
	}
}

func executeNetFetch(sb *sandbox, policy *netPolicy, opts netFetchOpts) (netFetchResult, error) {
	var bodyReader io.Reader
	if opts.body != "" {
		bodyReader = strings.NewReader(opts.body)
	}
	reqURL := opts.url.String()
	httpReq, err := http.NewRequestWithContext(sb.ctx, opts.method, reqURL, bodyReader)
	if err != nil {
		return netFetchResult{}, sanitizeNetError(err)
	}
	for k, v := range opts.headers {
		httpReq.Header.Set(k, v)
	}
	if httpReq.Header.Get("User-Agent") == "" {
		httpReq.Header.Set("User-Agent", "code-mode-mcp/"+serverVersion)
	}

	remaining := sb.remainingReadQuota()
	if remaining <= 0 {
		return netFetchResult{}, readQuotaExceededError()
	}
	if err := sb.ledger.checkNetQuota(1); err != nil {
		return netFetchResult{}, err
	}

	client := buildSafeHTTPClient(policy, opts.timeout)
	t0 := time.Now()
	resp, err := client.Do(httpReq)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		err = sanitizeNetError(err)
		dur := time.Since(t0).Milliseconds()
		auditURL := reqURL
		if resp != nil && resp.Request != nil && resp.Request.URL != nil {
			auditURL = resp.Request.URL.String()
		}
		sb.recordAuditNetEvent(auditNetEvent{Method: opts.method, URL: sanitizeAuditURL(auditURL), DurationMs: dur, Error: err.Error()})
		return netFetchResult{}, err
	}
	defer resp.Body.Close()
	auditURL := reqURL
	if resp.Request != nil && resp.Request.URL != nil {
		auditURL = resp.Request.URL.String()
	}
	auditURL = sanitizeAuditURL(auditURL)
	readLimit := min(int64(opts.maxBytes), remaining)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, readLimit+1))
	if err != nil {
		_ = sb.chargeReadQuota(int64(len(raw)))
		err = sanitizeNetError(err)
		dur := time.Since(t0).Milliseconds()
		sb.recordAuditNetEvent(auditNetEvent{Method: opts.method, URL: auditURL, Status: resp.StatusCode, DurationMs: dur, Error: err.Error()})
		return netFetchResult{}, err
	}
	truncated := len(raw) > opts.maxBytes
	if truncated {
		raw = raw[:opts.maxBytes]
	}
	if qErr := sb.chargeReadQuota(int64(len(raw))); qErr != nil {
		dur := time.Since(t0).Milliseconds()
		sb.recordAuditNetEvent(auditNetEvent{Method: opts.method, URL: auditURL, Status: resp.StatusCode, Bytes: len(raw), DurationMs: dur, Error: qErr.Error()})
		return netFetchResult{}, qErr
	}
	dur := time.Since(t0).Milliseconds()
	sb.recordAuditNetEvent(auditNetEvent{Method: opts.method, URL: auditURL, Status: resp.StatusCode, Bytes: len(raw), DurationMs: dur})

	return netFetchResult{
		statusCode: resp.StatusCode,
		status:     resp.Status,
		finalURL:   resp.Request.URL.String(),
		headers:    resp.Header,
		body:       raw,
		truncated:  truncated,
		durationMs: dur,
	}, nil
}

func buildNetFetchResponse(vm *goja.Runtime, opts netFetchOpts, res netFetchResult) goja.Value {
	respHeaders := make(map[string]string, len(res.headers))
	for k, vs := range res.headers {
		respHeaders[k] = strings.Join(vs, ", ")
	}
	var bodyStr string
	if opts.encoding == "base64" {
		bodyStr = base64.StdEncoding.EncodeToString(res.body)
	} else {
		bodyStr = string(res.body)
	}

	return vm.ToValue(map[string]any{
		"ok":         res.statusCode >= 200 && res.statusCode < 300,
		"status":     res.statusCode,
		"statusText": res.status,
		"url":        res.finalURL,
		"method":     opts.method,
		"headers":    respHeaders,
		"body":       bodyStr,
		"truncated":  res.truncated,
		"bytes":      len(res.body),
		"durationMs": res.durationMs,
		"json": func() any {
			if opts.encoding != "utf8" {
				panic(vm.NewGoError(errors.New("net.fetch: json() requires utf8 encoding")))
			}
			var out any
			if err := json.Unmarshal(res.body, &out); err != nil {
				panic(vm.NewGoError(fmt.Errorf("net.fetch: json parse error: %w", err)))
			}
			return out
		},
	})
}

func netFetch(vm *goja.Runtime, sb *sandbox, policy *netPolicy, readOnly bool, call goja.FunctionCall) goja.Value {
	opts := parseNetFetchOpts(vm, sb, policy, readOnly, call)
	res, err := executeNetFetch(sb, policy, opts)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	return buildNetFetchResponse(vm, opts, res)
}
