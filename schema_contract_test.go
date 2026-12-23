package main

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"code-mode-mcp/bench"
)

// collectLiveRuntimeBindings runs an offline Goja probe via runCodeExec and
// returns every non-baseline global symbol and namespace.method key bound in
// the VM. Data-map globals (vars, files) are recorded as top-level globals
// without treating their dynamic keys as API methods.
func collectLiveRuntimeBindings(t *testing.T, req ExecRequest) map[string]bool {
	t.Helper()
	req.Code = `(function() {
		var bound = {};
		var g = this;
		var keys = Object.keys(g);
		for (var i = 0; i < keys.length; i++) {
			var k = keys[i];
			var v = g[k];
			if (typeof v === "undefined") continue;
			if (v !== null && typeof v === "object" && !Array.isArray(v)) {
				bound[k] = Object.keys(v).sort();
			} else {
				bound[k] = null;
			}
		}
		return bound;
	})()`

	res := runCodeExec(req)
	if res.Error != "" {
		t.Fatalf("runtime binding probe failed: %s", res.Error)
	}
	raw, ok := res.Result.(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any from probe, got %T (%v)", res.Result, res.Result)
	}

	// Globals whose own keys are caller-provided data rather than host API methods.
	dataMapGlobals := map[string]bool{
		"vars":  true,
		"files": true,
	}

	baseline := getBaselineJSGlobals()
	symbols := make(map[string]bool)
	for name, val := range raw {
		if baseline[name] {
			continue
		}
		if dataMapGlobals[name] || val == nil {
			symbols[name] = true
			continue
		}
		subKeys, ok := val.([]any)
		if !ok || len(subKeys) == 0 {
			symbols[name] = true
			continue
		}
		for _, sk := range subKeys {
			method, ok := sk.(string)
			if !ok || method == "" {
				continue
			}
			symbols[name+"."+method] = true
		}
	}
	return symbols
}

func isJSIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '$'
}

func isJSIdentPart(b byte) bool {
	return isJSIdentStart(b) || (b >= '0' && b <= '9')
}

// extractBraceGroupItems extracts top-level comma-separated identifiers inside
// a balanced {...} group starting at openBraceIdx, ignoring nested {...}, [...],
// and (...) such as parameter lists or return shape annotations.
func extractBraceGroupItems(s string, openBraceIdx int) (items []string, closeIdx int) {
	depthBrace, depthParen, depthBracket := 0, 0, 0
	segStart := openBraceIdx + 1
	for i := openBraceIdx; i < len(s); i++ {
		switch s[i] {
		case '{':
			depthBrace++
		case '}':
			depthBrace--
			if depthBrace == 0 {
				if id := leadingIdent(strings.TrimSpace(s[segStart:i])); id != "" {
					items = append(items, id)
				}
				return items, i
			}
		case '(':
			depthParen++
		case ')':
			if depthParen > 0 {
				depthParen--
			}
		case '[':
			depthBracket++
		case ']':
			if depthBracket > 0 {
				depthBracket--
			}
		case ',':
			if depthBrace == 1 && depthParen == 0 && depthBracket == 0 {
				if id := leadingIdent(strings.TrimSpace(s[segStart:i])); id != "" {
					items = append(items, id)
				}
				segStart = i + 1
			}
		}
	}
	return items, len(s) - 1
}

func leadingIdent(s string) string {
	s = strings.TrimSpace(s)
	if len(s) == 0 || !isJSIdentStart(s[0]) {
		return ""
	}
	i := 1
	for i < len(s) && isJSIdentPart(s[i]) {
		i++
	}
	return s[:i]
}

// parseBraceAndDottedNamespaces extracts all `ns.{a,b,c}` and `ns.method`
// references from compact API text without matching inside nested return shapes.
func parseBraceAndDottedNamespaces(s string, out map[string]bool) {
	i := 0
	for i < len(s) {
		if !isJSIdentStart(s[i]) {
			i++
			continue
		}
		start := i
		for i < len(s) && isJSIdentPart(s[i]) {
			i++
		}
		ns := s[start:i]
		if i+1 < len(s) && s[i] == '.' {
			if s[i+1] == '{' {
				items, closeIdx := extractBraceGroupItems(s, i+1)
				for _, item := range items {
					out[ns+"."+item] = true
				}
				i = closeIdx + 1
				continue
			}
			if isJSIdentStart(s[i+1]) {
				mStart := i + 1
				mEnd := mStart + 1
				for mEnd < len(s) && isJSIdentPart(s[mEnd]) {
					mEnd++
				}
				out[ns+"."+s[mStart:mEnd]] = true
				i = mEnd
				continue
			}
		}
	}
}

// parseToolDescSymbols extracts top-level globals and namespace.method entries
// from a code_read or code_exec `code` parameter description.
func parseToolDescSymbols(desc string) map[string]bool {
	out := make(map[string]bool)
	parseBraceAndDottedNamespaces(desc, out)

	// Extract top-level comma-separated global names from the API list portion
	// (skipping brace-expanded namespaces and dotted names already parsed above).
	depthBrace, depthParen, depthBracket := 0, 0, 0
	segStart := 0
	flush := func(seg string) {
		seg = strings.TrimSpace(seg)
		// Strip leading prose sentences ending with ". " or "+ ".
		if idx := strings.LastIndex(seg, ". "); idx >= 0 {
			seg = strings.TrimSpace(seg[idx+2:])
		}
		if idx := strings.LastIndex(seg, "+ "); idx >= 0 {
			seg = strings.TrimSpace(seg[idx+2:])
		}
		seg = strings.TrimRight(seg, ".")
		if seg == "" || strings.ContainsAny(seg, ".{(") {
			return
		}
		if id := leadingIdent(seg); id == seg {
			out[id] = true
		}
	}
	for i := 0; i < len(desc); i++ {
		switch desc[i] {
		case '{':
			depthBrace++
		case '}':
			if depthBrace > 0 {
				depthBrace--
			}
		case '(':
			depthParen++
		case ')':
			if depthParen > 0 {
				depthParen--
			}
		case '[':
			depthBracket++
		case ']':
			if depthBracket > 0 {
				depthBracket--
			}
		case ',':
			if depthBrace == 0 && depthParen == 0 && depthBracket == 0 {
				flush(desc[segStart:i])
				segStart = i + 1
			}
		}
	}
	flush(desc[segStart:])
	return out
}

// parseAPIReferenceSymbols extracts every documented top-level global and
// namespace.method from apiReference in mcp_rpc.go.
func parseAPIReferenceSymbols(ref string) map[string]bool {
	out := make(map[string]bool)
	section := ""
	for _, rawLine := range strings.Split(ref, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			section = ""
			continue
		}
		switch {
		case strings.HasPrefix(line, "Globals:"):
			section = "globals"
			continue
		case strings.HasPrefix(line, "fs ("):
			section = "fs"
			continue
		case strings.HasPrefix(line, "Flags & Guardrails:"):
			section = "flags"
			continue
		}

		// Single-line namespace sections: "git (read-only): ...", "zip (...): ...", "net (...): ...", "sh (code_exec): ..."
		if colonIdx := strings.Index(line, ":"); colonIdx > 0 && !strings.HasPrefix(rawLine, "  ") {
			headerNS := leadingIdent(line[:colonIdx])
			if headerNS == "git" || headerNS == "zip" || headerNS == "net" || headerNS == "sh" {
				section = ""
				body := line[colonIdx+1:]
				for _, part := range strings.Split(body, "|") {
					if arrow := strings.Index(part, "->"); arrow >= 0 {
						part = part[:arrow]
					}
					for _, sub := range strings.Split(part, "/") {
						if id := leadingIdent(sub); id != "" {
							out[headerNS+"."+id] = true
							if headerNS == "sh" && id == "$" {
								out["$"] = true
							}
						}
					}
				}
				continue
			}
		}

		switch section {
		case "globals":
			parseBraceAndDottedNamespaces(line, out)
			for _, stmt := range strings.Split(line, ";") {
				left := stmt
				if arrow := strings.Index(left, "->"); arrow >= 0 {
					left = left[:arrow]
				}
				for _, tok := range strings.Split(left, "/") {
					tok = strings.TrimSpace(tok)
					if strings.Contains(tok, ".") {
						continue
					}
					if id := leadingIdent(tok); id != "" {
						out[id] = true
					}
				}
			}
		case "fs":
			left := line
			if arrow := strings.Index(left, "->"); arrow >= 0 {
				left = left[:arrow]
			}
			for _, tok := range strings.Split(left, "/") {
				if id := leadingIdent(tok); id != "" {
					out["fs."+id] = true
				}
			}
		}
	}
	return out
}

func findToolByName(t *testing.T, tools []map[string]any, name string) map[string]any {
	t.Helper()
	for _, tool := range tools {
		if tool["name"] == name {
			return tool
		}
	}
	t.Fatalf("tool %q not found in tools/list", name)
	return nil
}

func getToolCodeDescription(t *testing.T, tool map[string]any) string {
	t.Helper()
	schema, ok := tool["inputSchema"].(map[string]any)
	if !ok {
		t.Fatalf("tool %v missing inputSchema", tool["name"])
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("tool %v missing inputSchema.properties", tool["name"])
	}
	codeProp, ok := props["code"].(map[string]any)
	if !ok {
		t.Fatalf("tool %v missing code property", tool["name"])
	}
	desc, ok := codeProp["description"].(string)
	if !ok {
		t.Fatalf("tool %v code property missing description", tool["name"])
	}
	return desc
}

func TestRuntimeBindingsMatchMetadataContract(t *testing.T) {
	dir := t.TempDir()
	allowTrue := true

	// 1. Read-only mode (net.fetch disabled)
	prevPolicy := setGlobalNetPolicy(nil)
	t.Cleanup(func() { setGlobalNetPolicy(prevPolicy) })

	roBindings := collectLiveRuntimeBindings(t, ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
	})
	if roBindings["net.fetch"] {
		t.Fatal("expected net.fetch to be unbound when global net policy is disabled")
	}
	if roBindings["$"] || roBindings["sh.run"] || roBindings["fs.write"] || roBindings["files"] {
		t.Fatalf("read-only mode unexpectedly exposed write/shell bindings: %v", slices.Sorted(maps.Keys(roBindings)))
	}

	// 2. Read-only mode with net.fetch enabled
	setGlobalNetPolicy(&netPolicy{Enabled: true, AllowHosts: []string{"example.com"}})
	roNetBindings := collectLiveRuntimeBindings(t, ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
	})
	if !roNetBindings["net.fetch"] {
		t.Fatal("expected net.fetch to be bound when global net policy is enabled")
	}

	// 3. Read-write mode with shell, vars, files, and net.fetch enabled
	rwBindings := collectLiveRuntimeBindings(t, ExecRequest{
		Cwd:        dir,
		ReadOnly:   false,
		AllowShell: &allowTrue,
		Vars:       map[string]any{"probe": "1"},
		Files:      map[string]string{"contract_probe.txt": "ok"},
	})

	apiSymbols := parseAPIReferenceSymbols(apiReference)
	tools := toolsList()
	readCodeDesc := getToolCodeDescription(t, findToolByName(t, tools, "code_read"))
	execCodeDesc := getToolCodeDescription(t, findToolByName(t, tools, "code_exec"))
	readSymbols := parseToolDescSymbols(readCodeDesc)
	execSymbols := parseToolDescSymbols(execCodeDesc)

	// Intentional mode-boundary allowlist: bindExecGlobals always initializes `vars`
	// to an empty {} object, while `vars` is only an accepted input parameter on code_exec.
	readOnlyExecOnlyGlobals := map[string]string{
		"vars": "bound as empty {} by bindExecGlobals; exposed as input parameter only on code_exec",
	}

	// Every live binding across all modes must be documented in apiReference.
	allLive := make(map[string]bool)
	for k := range roNetBindings {
		allLive[k] = true
	}
	for k := range rwBindings {
		allLive[k] = true
	}
	for _, sym := range slices.Sorted(maps.Keys(allLive)) {
		if !apiSymbols[sym] {
			t.Errorf("live runtime binding %q is missing from apiReference in mcp_rpc.go", sym)
		}
	}

	// Every read-only live binding (including opt-in net.fetch) must be documented in code_read.
	for _, sym := range slices.Sorted(maps.Keys(roNetBindings)) {
		if _, execOnly := readOnlyExecOnlyGlobals[sym]; execOnly {
			continue
		}
		if !readSymbols[sym] {
			t.Errorf("live read-only binding %q is missing from code_read inputSchema.properties.code.description in mcp_rpc.go", sym)
		}
	}

	// Every write/exec-only live binding (plus readOnlyExecOnlyGlobals) must be documented in code_exec.
	for _, sym := range slices.Sorted(maps.Keys(rwBindings)) {
		if roNetBindings[sym] {
			if _, execOnly := readOnlyExecOnlyGlobals[sym]; !execOnly {
				continue
			}
		}
		if !execSymbols[sym] {
			t.Errorf("live code_exec binding %q is missing from code_exec inputSchema.properties.code.description in mcp_rpc.go", sym)
		}
	}

	// Verify code_api RPC handler returns apiReference verbatim.
	job, _, err := decodeRPCJob([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"code_api","arguments":{}}}`))
	if err != nil {
		t.Fatalf("decodeRPCJob(code_api): %v", err)
	}
	resp := handleRPCJob(job)
	if resp == nil || resp.Error != nil {
		t.Fatalf("handleRPCJob(code_api) failed: %+v", resp)
	}
	resMap := resp.Result.(map[string]any)
	content := resMap["content"].([]map[string]any)
	if len(content) != 1 || content[0]["text"] != apiReference {
		t.Fatalf("code_api response did not return apiReference verbatim")
	}
}

func expectedSchemaTypeForGoType(t *testing.T, fieldName string, typ reflect.Type) string {
	t.Helper()
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch typ.Kind() {
	case reflect.String:
		return "string"
	case reflect.Int, reflect.Int64, reflect.Int32:
		return "integer"
	case reflect.Bool:
		return "boolean"
	case reflect.Map:
		return "object"
	default:
		t.Fatalf("unsupported ExecRequest field %q type %s in schema contract test", fieldName, typ)
		return ""
	}
}

func TestExecRequestMatchesToolsListContract(t *testing.T) {
	// Explicit allowlist of internal or mode-restricted ExecRequest JSON fields.
	type fieldScope int
	const (
		scopeBoth fieldScope = iota
		scopeReadOnly
		scopeExecOnly
		scopeInternal
	)
	fieldPolicy := map[string]fieldScope{
		"readOnly":     scopeInternal, // forced by handleDecodedCodeToolCall based on tool name
		"outputId":     scopeReadOnly, // cached output paging is exposed on code_read
		"outputOffset": scopeReadOnly, // cached output paging is exposed on code_read
		"vars":         scopeExecOnly, // write/template input map for code_exec
		"files":        scopeExecOnly, // atomic staged file map for code_exec
		"dryRun":       scopeExecOnly, // diff preview mode for code_exec
		"atomic":       scopeExecOnly, // rollback control for code_exec
		"diffMode":     scopeExecOnly, // diff formatting for code_exec
		"allowShell":   scopeExecOnly, // shell toggle for code_exec
	}

	tools := toolsList()
	readProps := findToolByName(t, tools, "code_read")["inputSchema"].(map[string]any)["properties"].(map[string]any)
	execProps := findToolByName(t, tools, "code_exec")["inputSchema"].(map[string]any)["properties"].(map[string]any)

	reqType := reflect.TypeOf(ExecRequest{})
	knownJSONFields := make(map[string]string)

	for i := 0; i < reqType.NumField(); i++ {
		f := reqType.Field(i)
		tag := f.Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		jsonName := strings.Split(tag, ",")[0]
		if jsonName == "" || jsonName == "-" {
			continue
		}
		wantType := expectedSchemaTypeForGoType(t, f.Name, f.Type)
		knownJSONFields[jsonName] = wantType

		scope := fieldPolicy[jsonName] // defaults to scopeBoth
		checkTool := func(toolName string, props map[string]any, shouldExist bool) {
			propRaw, exists := props[jsonName]
			if shouldExist && !exists {
				t.Errorf("ExecRequest field %s (json:%q) is missing from %s inputSchema.properties in mcp_rpc.go", f.Name, jsonName, toolName)
				return
			}
			if !shouldExist && exists {
				t.Errorf("ExecRequest field %s (json:%q) should not be exposed in %s inputSchema.properties", f.Name, jsonName, toolName)
				return
			}
			if shouldExist {
				propMap := propRaw.(map[string]any)
				if gotType, _ := propMap["type"].(string); gotType != wantType {
					t.Errorf("%s property %q has type %q, want %q (from ExecRequest.%s)", toolName, jsonName, gotType, wantType, f.Name)
				}
			}
		}

		switch scope {
		case scopeBoth:
			checkTool("code_read", readProps, true)
			checkTool("code_exec", execProps, true)
		case scopeReadOnly:
			checkTool("code_read", readProps, true)
			checkTool("code_exec", execProps, false)
		case scopeExecOnly:
			checkTool("code_read", readProps, false)
			checkTool("code_exec", execProps, true)
		case scopeInternal:
			checkTool("code_read", readProps, false)
			checkTool("code_exec", execProps, false)
		}
	}

	// Reverse check: every schema property in toolsList() must exist on ExecRequest.
	for _, pair := range []struct {
		name  string
		props map[string]any
	}{
		{"code_read", readProps},
		{"code_exec", execProps},
	} {
		for _, propName := range slices.Sorted(maps.Keys(pair.props)) {
			if _, ok := knownJSONFields[propName]; !ok {
				t.Errorf("%s inputSchema.properties contains %q, which has no matching JSON field on ExecRequest", pair.name, propName)
			}
		}
	}
}

func queryBenchToolsList(t *testing.T) []map[string]any {
	t.Helper()
	srv := bench.NewMCPBenchServer("", "")
	var out bytes.Buffer
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n")
	if err := srv.ServeStdio(in, &out); err != nil {
		t.Fatalf("bench ServeStdio(tools/list): %v", err)
	}
	var resp struct {
		Result struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("unmarshal bench tools/list response: %v (raw=%q)", err, out.String())
	}
	if resp.Error != nil {
		t.Fatalf("bench tools/list returned RPC error: %+v", resp.Error)
	}
	return resp.Result.Tools
}

func stringSliceFromAny(v any) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok {
				out = append(out, str)
			}
		}
		return out
	default:
		return nil
	}
}

func TestBenchToolsMatchPrimarySchemasContract(t *testing.T) {
	primaryTools := toolsList()
	benchTools := queryBenchToolsList(t)

	// Intentional differences documented in bench/mcp_handlers.go:L259-L265:
	// - runId is added by bench to identify the isolated benchmark run
	// - cwd is stripped by bench to enforce workspace jailing to the run directory
	benchAddedParams := map[string]string{
		"runId": "string",
	}
	benchStrippedParams := map[string]bool{
		"cwd": true,
	}

	pairs := []struct {
		primary string
		bench   string
	}{
		{primary: "code_read", bench: "bench_code_read"},
		{primary: "code_exec", bench: "bench_code_exec"},
	}

	for _, pair := range pairs {
		pTool := findToolByName(t, primaryTools, pair.primary)
		bTool := findToolByName(t, benchTools, pair.bench)

		pProps := pTool["inputSchema"].(map[string]any)["properties"].(map[string]any)
		bProps := bTool["inputSchema"].(map[string]any)["properties"].(map[string]any)

		// Verify bench-added parameters exist with expected types.
		for param, wantType := range benchAddedParams {
			raw, ok := bProps[param]
			if !ok {
				t.Errorf("%s is missing expected bench parameter %q", pair.bench, param)
				continue
			}
			gotType, _ := raw.(map[string]any)["type"].(string)
			if gotType != wantType {
				t.Errorf("%s parameter %q has type %q, want %q", pair.bench, param, gotType, wantType)
			}
		}

		// Verify bench-stripped parameters are not exposed.
		for param := range benchStrippedParams {
			if _, ok := bProps[param]; ok {
				t.Errorf("%s should not expose stripped parameter %q", pair.bench, param)
			}
		}

		// Verify every primary parameter (except stripped) matches in bench.
		for _, name := range slices.Sorted(maps.Keys(pProps)) {
			if benchStrippedParams[name] {
				continue
			}
			bRaw, ok := bProps[name]
			if !ok {
				t.Errorf("%s is missing parameter %q exposed by %s", pair.bench, name, pair.primary)
				continue
			}
			pMap := pProps[name].(map[string]any)
			bMap := bRaw.(map[string]any)

			if pMap["type"] != bMap["type"] {
				t.Errorf("%s.%s type = %v, want %v (from %s)", pair.bench, name, bMap["type"], pMap["type"], pair.primary)
			}

			pEnum := stringSliceFromAny(pMap["enum"])
			bEnum := stringSliceFromAny(bMap["enum"])
			if !slices.Equal(pEnum, bEnum) {
				t.Errorf("%s.%s enum = %v, want %v (from %s)", pair.bench, name, bEnum, pEnum, pair.primary)
			}
		}

		// Reverse check: bench must not expose extra forwarded params absent from primary.
		for _, name := range slices.Sorted(maps.Keys(bProps)) {
			if _, added := benchAddedParams[name]; added {
				continue
			}
			if _, ok := pProps[name]; !ok {
				t.Errorf("%s exposes unexpected parameter %q not present in %s", pair.bench, name, pair.primary)
			}
		}
	}
}

func extractMainFlagsAndEnvVars(t *testing.T) (flags []string, envVars []string) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}

	flagSet := make(map[string]bool)
	envSet := make(map[string]bool)

	flagValueFuncs := map[string]int{
		"String": 0, "Int": 0, "Int64": 0, "Uint": 0, "Uint64": 0, "Bool": 0, "Float64": 0, "Duration": 0,
		"StringVar": 1, "IntVar": 1, "Int64Var": 1, "UintVar": 1, "Uint64Var": 1, "BoolVar": 1, "Float64Var": 1, "DurationVar": 1,
	}

	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkgIdent, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}

		switch pkgIdent.Name {
		case "flag":
			if argIdx, isFlagDef := flagValueFuncs[sel.Sel.Name]; isFlagDef && len(call.Args) > argIdx {
				if lit, ok := call.Args[argIdx].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if name, err := strconv.Unquote(lit.Value); err == nil && name != "" {
						flagSet["-"+name] = true
					}
				}
			}
		case "os":
			if sel.Sel.Name == "Getenv" && len(call.Args) == 1 {
				if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if name, err := strconv.Unquote(lit.Value); err == nil && strings.HasPrefix(name, "CODE_MODE_") {
						envSet[name] = true
					}
				}
			}
		}
		return true
	})

	return slices.Sorted(maps.Keys(flagSet)), slices.Sorted(maps.Keys(envSet))
}

func TestCLIFlagsAndEnvVarsMatchAPIReferenceContract(t *testing.T) {
	flags, envVars := extractMainFlagsAndEnvVars(t)
	if len(flags) == 0 || len(envVars) == 0 {
		t.Fatalf("failed to extract CLI flags (%v) or CODE_MODE_* env vars (%v) from main.go", flags, envVars)
	}

	idx := strings.Index(apiReference, "Flags & Guardrails:")
	if idx < 0 {
		t.Fatal("apiReference is missing 'Flags & Guardrails:' section")
	}
	flagSection := apiReference[idx:]

	tokens := make(map[string]bool)
	for _, tok := range strings.FieldsFunc(flagSection, func(r rune) bool {
		switch r {
		case ' ', '\t', '\n', '\r', '|', '/', ',', ';', '(', ')', ':':
			return true
		default:
			return false
		}
	}) {
		tokens[tok] = true
	}

	for _, f := range flags {
		if !tokens[f] {
			t.Errorf("CLI flag %q defined in main.go is missing from apiReference Flags & Guardrails section in mcp_rpc.go", f)
		}
	}
	for _, e := range envVars {
		if !tokens[e] {
			t.Errorf("environment variable %q defined in main.go is missing from apiReference Flags & Guardrails section in mcp_rpc.go", e)
		}
	}
}
