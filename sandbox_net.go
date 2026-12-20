package main

import (
	"context"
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
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
)

const (
	defaultNetTimeoutMs = 10000
	maxNetTimeoutMs     = 30000
	defaultNetMaxBytes  = 256 * 1024
	hardNetMaxBytes     = 2 * 1024 * 1024
	maxNetRedirects     = 5
	maxNetBodyReqBytes  = 512 * 1024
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
	Enabled             bool
	AllowHosts          []string
	allowPrivateForTest bool
}

var globalNetPolicy atomic.Pointer[netPolicy]

func setGlobalNetPolicy(p *netPolicy) *netPolicy {
	return globalNetPolicy.Swap(p)
}

func getGlobalNetPolicy() *netPolicy {
	return globalNetPolicy.Load()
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
		return nil, fmt.Errorf("invalid URL: %w", err)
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

func buildSafeHTTPClient(policy *netPolicy, timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: timeout}
	lookup := net.DefaultResolver
	transport := &http.Transport{
		Proxy:             nil, // prevent HTTP_PROXY/HTTPS_PROXY SSRF bypass
		DisableKeepAlives: true,
		DialContext: func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("invalid dial address %q: %w", addr, err)
			}
			if !isHostAllowed(host, policy.AllowHosts) {
				return nil, fmt.Errorf("dial host %q denied by allowlist", host)
			}
			if policy.allowPrivateForTest {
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
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxNetRedirects {
				return fmt.Errorf("too many redirects (max %d)", maxNetRedirects)
			}
			if _, err := validateFetchURL(req.URL.String(), policy); err != nil {
				return fmt.Errorf("redirect blocked: %w", err)
			}
			if prev := via[len(via)-1]; !strings.EqualFold(prev.URL.Hostname(), req.URL.Hostname()) {
				req.Header.Del("Cookie")
				req.Header.Del("Authorization")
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
		panic(vm.NewGoError(err))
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
		return netFetchResult{}, err
	}
	for k, v := range opts.headers {
		httpReq.Header.Set(k, v)
	}
	if httpReq.Header.Get("User-Agent") == "" {
		httpReq.Header.Set("User-Agent", "code-mode-mcp/"+serverVersion)
	}

	client := buildSafeHTTPClient(policy, opts.timeout)
	t0 := time.Now()
	resp, err := client.Do(httpReq)
	if err != nil {
		dur := time.Since(t0).Milliseconds()
		sb.recordAuditNetEvent(auditNetEvent{Method: opts.method, URL: reqURL, DurationMs: dur, Error: err.Error()})
		return netFetchResult{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(opts.maxBytes)+1))
	if err != nil {
		dur := time.Since(t0).Milliseconds()
		sb.recordAuditNetEvent(auditNetEvent{Method: opts.method, URL: reqURL, Status: resp.StatusCode, DurationMs: dur, Error: err.Error()})
		return netFetchResult{}, err
	}
	truncated := len(raw) > opts.maxBytes
	if truncated {
		raw = raw[:opts.maxBytes]
	}
	dur := time.Since(t0).Milliseconds()
	sb.recordAuditNetEvent(auditNetEvent{Method: opts.method, URL: reqURL, Status: resp.StatusCode, Bytes: len(raw), DurationMs: dur})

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
	bodyStr := string(res.body)
	if opts.encoding == "base64" {
		bodyStr = base64.StdEncoding.EncodeToString(res.body)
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
