package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"code-mode-mcp/bench"
	"code-mode-mcp/internal/mcpschema"
)

func execRequestJSONFields(t *testing.T) map[string]reflect.Type {
	t.Helper()
	rt := reflect.TypeOf(ExecRequest{})
	fields := make(map[string]reflect.Type, rt.NumField())
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" {
			name = f.Name
		}
		fields[name] = f.Type
	}
	return fields
}

func toolsByNameFromRPC(t *testing.T) map[string]map[string]any {
	t.Helper()
	resp := handleRPCJob(rpcJob{
		req: rpcRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage(`1`),
			Method:  "tools/list",
		},
	})
	if resp == nil || resp.Error != nil {
		t.Fatalf("tools/list RPC failed: %+v", resp)
	}
	var tools []map[string]any
	switch rv := resp.Result.(type) {
	case mcpToolsListResult:
		var ok bool
		tools, ok = rv.Tools.([]map[string]any)
		if !ok {
			t.Fatalf("unexpected tools slice type %T", rv.Tools)
		}
	case map[string]any:
		var ok bool
		tools, ok = rv["tools"].([]map[string]any)
		if !ok {
			t.Fatalf("unexpected tools slice type %T", rv["tools"])
		}
	default:
		t.Fatalf("unexpected tools/list result type %T", resp.Result)
	}
	byName := make(map[string]map[string]any, len(tools))
	for _, tool := range tools {
		name, _ := tool["name"].(string)
		byName[name] = tool
	}
	return byName
}

func TestExecRequestSchemaParity(t *testing.T) {
	reqFields := execRequestJSONFields(t)
	tools := toolsByNameFromRPC(t)

	// Internal-only fields set by the server based on the tool name, never exposed in schemas.
	internalOnly := map[string]bool{}
	var decodedReq ExecRequest
	if err := json.Unmarshal([]byte(`{"readOnly":true,"requireCwd":true}`), &decodedReq); err != nil {
		t.Fatalf("unexpected error unmarshaling ExecRequest with internal fields: %v", err)
	}
	if decodedReq.ReadOnly {
		t.Fatalf("ExecRequest.ReadOnly must ignore JSON wire input, got ReadOnly=true")
	}
	if decodedReq.RequireCwd {
		t.Fatalf("ExecRequest.RequireCwd must ignore JSON wire input, got RequireCwd=true")
	}
	if _, exposed := reqFields["readOnly"]; exposed {
		t.Fatalf("ExecRequest must not expose readOnly as a JSON field")
	}
	if _, exposed := reqFields["requireCwd"]; exposed {
		t.Fatalf("ExecRequest must not expose requireCwd as a JSON field")
	}
	// Write/shell-only fields exposed on code_exec but excluded from code_read.
	writeOnly := map[string]bool{
		"files":      true,
		"edits":      true,
		"dryRun":     true,
		"atomic":     true,
		"diffMode":   true,
		"allowShell": true,
	}

	readTool, ok := tools["code_read"]
	if !ok {
		t.Fatalf("tools/list missing code_read")
	}
	execTool, ok := tools["code_exec"]
	if !ok {
		t.Fatalf("tools/list missing code_exec")
	}

	readProps := readTool["inputSchema"].(map[string]any)["properties"].(map[string]any)
	execProps := execTool["inputSchema"].(map[string]any)["properties"].(map[string]any)

	// Every exported JSON field on ExecRequest must be accounted for in code_exec (or internalOnly)
	// and in code_read (or internalOnly + writeOnly).
	for field, goType := range reqFields {
		if internalOnly[field] {
			if _, exists := execProps[field]; exists {
				t.Errorf("code_exec schema must not expose internal field %q", field)
			}
			if _, exists := readProps[field]; exists {
				t.Errorf("code_read schema must not expose internal field %q", field)
			}
			continue
		}
		wantType := expectedSchemaTypeForGoType(t, field, goType)
		if raw, exists := execProps[field]; !exists {
			t.Errorf("ExecRequest JSON field %q is missing from code_exec schema (add to internal/mcpschema or explicit exclusion list)", field)
		} else if prop, ok := raw.(map[string]any); !ok || prop["type"] != wantType {
			t.Errorf("code_exec schema field %q has type %v, want %q", field, prop["type"], wantType)
		}
		if writeOnly[field] {
			if _, exists := readProps[field]; exists {
				t.Errorf("code_read schema must not expose write-only field %q", field)
			}
		} else {
			if raw, exists := readProps[field]; !exists {
				t.Errorf("ExecRequest JSON field %q is missing from code_read schema (add to internal/mcpschema or explicit exclusion list)", field)
			} else if prop, ok := raw.(map[string]any); !ok || prop["type"] != wantType {
				t.Errorf("code_read schema field %q has type %v, want %q", field, prop["type"], wantType)
			}
		}
	}

	// Ensure neither schema advertises properties that ExecRequest does not accept.
	for prop := range readProps {
		if _, ok := reqFields[prop]; !ok {
			t.Errorf("code_read schema advertises unknown property %q not present on ExecRequest", prop)
		}
	}
	for prop := range execProps {
		if _, ok := reqFields[prop]; !ok {
			t.Errorf("code_exec schema advertises unknown property %q not present on ExecRequest", prop)
		}
	}

	// Verify previously omitted parameters and description entries are present.
	for _, want := range []string{"vars", "timeoutMs", "outputId", "outputOffset"} {
		if _, exists := readProps[want]; !exists {
			t.Errorf("code_read schema missing %q", want)
		}
		if _, exists := execProps[want]; !exists {
			t.Errorf("code_exec schema missing %q", want)
		}
	}

	readCodeDesc, _ := readProps["code"].(map[string]any)["description"].(string)
	for _, tok := range []string{
		"net.fetch",
		"out.{limit,",
		"console.*",
		"preview",
		"readLines(p,s?,e?)->string",
		"grep(re,globOrDir?,opts?)->[{file,line,text}]",
		"**/*.ext",
		"opts.paths",
		"diff(stat|{path,paths,rev,base,head,staged})",
	} {
		if !strings.Contains(readCodeDesc, tok) {
			t.Errorf("code_read code description missing %q: %s", tok, readCodeDesc)
		}
	}

	execToolDesc, _ := execTool["description"].(string)
	for _, tok := range []string{"replaceAll", "append"} {
		if !strings.Contains(execToolDesc, tok) {
			t.Errorf("code_exec tool description missing %q: %s", tok, execToolDesc)
		}
	}

	execCodeDesc, _ := execProps["code"].(map[string]any)["description"].(string)
	for _, tok := range []string{"net.fetch", "outputId", "replaceAll"} {
		if !strings.Contains(execCodeDesc, tok) {
			t.Errorf("code_exec code description missing %q: %s", tok, execCodeDesc)
		}
	}

	for toolName, props := range map[string]map[string]any{
		"code_read": readProps,
		"code_exec": execProps,
	} {
		varsDesc, _ := props["vars"].(map[string]any)["description"].(string)
		if !strings.Contains(varsDesc, "JSON values") {
			t.Errorf("%s vars description must mention JSON values, got %q", toolName, varsDesc)
		}
		if strings.Contains(strings.ToLower(varsDesc), "raw string") {
			t.Errorf("%s vars description must not describe vars as raw strings, got %q", toolName, varsDesc)
		}
	}
}

func TestCodeAPIReferenceContract(t *testing.T) {
	resp := handleRPCJob(rpcJob{
		req: rpcRequest{
			JSONRPC: "2.0",
			ID:      json.RawMessage(`2`),
			Method:  "tools/call",
			Params:  json.RawMessage(`{"name":"code_api","arguments":{}}`),
		},
	})
	if resp == nil || resp.Error != nil {
		t.Fatalf("code_api RPC failed: %+v", resp)
	}
	doc := resp.Result.(mcpTextOnlyResult).Content[0].Text

	requiredTokens := []string{
		// Worker concurrency flag & default
		"-workers",
		"CODE_MODE_WORKERS",
		fmt.Sprintf("default %d", defaultStdioWorkers),
		// Guardrail quotas matched against active constants
		fmt.Sprintf("%d shell", maxShellCallsPerExec),
		fmt.Sprintf("%d net", maxNetCallsPerExec),
		fmt.Sprintf("%dMiB read", maxReadBytesPerExec>>20),
		fmt.Sprintf("%dMiB stat scan", maxStatScanBytesPerExec>>20),
		fmt.Sprintf("%d jobs", maxConcurrentJobs),
		// net.fetch options
		"method?",
		"headers?",
		"body?",
		"timeoutMs?",
		"timeout?",
		"maxBytes?",
		"encoding?",
		// fs.grep / fs.grepMany / fs.findSymbol / fs.callers options & defaults
		"ignoreCase?",
		"flags?",
		"maxHits=200",
		"maxHitsPerPattern?",
		"maxResults=20",
		"maxCallers=60",
		"includeText?",
		// zip.list / zip.read options
		"maxEntries?",
		"read(p, entry, startOrOpts?, end?) (opts:{startLine?,start?,endLine?,end?,maxBytes?,encoding?})",
		// git.log count aliases
		"log(optsOrN?) ({n/maxCount/limit/count/max,",
		// fs.edit editsApplied, all alias, and multi-file fs.replaceAll helper
		"editsApplied?",
		"all?",
		"replaceAll(pathOrPaths,",
		"filesScanned",
		"filesChanged",
		"totalOccurrences",
		// fs.editLines return shape and options
		"editLines(p, s, e, rep, opts?) -> {ok,changed,file,dryRun,startLine?,endLine?,diff?,error?}",
		"opts:{expectStart?,expectEnd?,soft?,optional?}",
		// detached sh.run return shape
		"{detached,running,ok,jobId,code,stdout,stderr,timedOut,durationMs,elapsedMs}",
		// canonical shell helper option keys
		"run(cmd,opts?) (opts:{stdin?,head?,tail?,grep?,print?,detachAfterMs?,timeoutMs?,timeout?}",
		"check(cmd,optsOrRe?) (opts:{stdin?,filter?,maxMatches?,tailLines?,contextLines?,detachAfterMs?,timeoutMs?,timeout?})",
		"parallel(cmds,opts?) (opts:{stdin?,head?,tail?,grep?,print?,timeoutMs?,timeout?})",
		"checkAll(cmds,opts?) (opts:{stdin?,filter?,maxMatches?,tailLines?,contextLines?,timeoutMs?,timeout?}",
		// non-enumerable sh.run / sh.parallel / sh.wait / sh.check / sh.checkAll stream properties
		"run/parallel/wait expose lazy non-enumerable .output/.out",
		".stdout",
		".stderr",
		".output",
		".out",
		// strict unknown-option validation
		"TypeError",
		// vars accepts arbitrary JSON values
		"vars -> JSON value map",
	}

	for _, tok := range requiredTokens {
		if !strings.Contains(doc, tok) {
			t.Errorf("code_api reference missing %q", tok)
		}
	}
	if strings.Contains(strings.ToLower(doc), "raw string") {
		t.Errorf("code_api reference must not describe vars as raw strings")
	}

	// Every method registered on the host API descriptors must appear in both apiReference and README.md.
	readmeBytes, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	readme := string(readmeBytes)

	for _, tok := range []string{
		"{ expectStart, expectEnd, soft, optional }",
		"n/maxCount/limit/count/max",
		"{ stdin, head, tail, grep, print, detachAfterMs, timeoutMs, timeout }",
		"{ stdin, filter, maxMatches, tailLines, contextLines, detachAfterMs, timeoutMs, timeout }",
		"{ stdin, head, tail, grep, print, timeoutMs, timeout }",
		"{ stdin, filter, maxMatches, tailLines, contextLines, timeoutMs, timeout }",
	} {
		if !strings.Contains(readme, tok) {
			t.Errorf("README.md missing option alias token %q", tok)
		}
	}

	globalsSection := extractAPIReferenceSection(t, doc, "Globals:", "fs (jailed to cwd):")
	fsSection := extractAPIReferenceSection(t, doc, "fs (jailed to cwd):", "git (read-only):")
	gitSection := extractAPIReferenceSection(t, doc, "git (read-only):", "zip (read-only):")
	zipSection := extractAPIReferenceSection(t, doc, "zip (read-only):", "net (")
	shSection := extractAPIReferenceSection(t, doc, "sh (code_exec):", "Flags & Guardrails:")

	descriptorChecks := []struct {
		ns           string
		desc         *hostAPIDescriptor
		apiSection   string
		apiQualified bool
	}{
		{"fs", fsReadWriteDescriptor, fsSection, false},
		{"git", gitDescriptor, gitSection, false},
		{"zip", zipDescriptor, zipSection, false},
		{"sh", shDescriptor, shSection, false},
		{"console", consoleDescriptor, globalsSection, true},
		{"out", outDescriptor, globalsSection, true},
		{"session", sessionDescriptor, globalsSection, true},
	}

	for _, check := range descriptorChecks {
		if len(check.desc.names) == 0 {
			t.Fatalf("%s descriptor has no registered methods", check.ns)
		}
		for _, method := range check.desc.names {
			var inAPI bool
			if check.apiQualified {
				inAPI = docHasNamespaceMethod(check.apiSection, check.ns, method)
			} else {
				inAPI = sectionHasMethodToken(check.apiSection, method)
			}
			if !inAPI {
				t.Errorf("registered method %s.%s is missing from apiReference in mcp_rpc.go", check.ns, method)
			}
			if !docHasNamespaceMethod(readme, check.ns, method) {
				t.Errorf("registered method %s.%s is missing from README.md", check.ns, method)
			}
		}
	}
}

func extractAPIReferenceSection(t *testing.T, doc, startMarker, endMarker string) string {
	t.Helper()
	start := strings.Index(doc, startMarker)
	if start < 0 {
		t.Fatalf("apiReference missing section marker %q", startMarker)
	}
	rest := doc[start:]
	if endMarker == "" {
		return rest
	}
	end := strings.Index(rest, endMarker)
	if end < 0 {
		t.Fatalf("apiReference missing end marker %q after %q", endMarker, startMarker)
	}
	return rest[:end]
}

func sectionHasMethodToken(section, method string) bool {
	for _, tok := range strings.FieldsFunc(section, func(r rune) bool {
		switch r {
		case ' ', '\t', '\n', '\r', '(', ')', '/', '|', ',', '{', '}', '.', ':':
			return true
		default:
			return false
		}
	}) {
		if tok == method {
			return true
		}
	}
	return false
}

func isJSIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
}

func docHasNamespaceMethod(doc, ns, method string) bool {
	direct := ns + "." + method
	for off := 0; off < len(doc); {
		idx := strings.Index(doc[off:], direct)
		if idx < 0 {
			break
		}
		pos := off + idx
		leftOK := pos == 0 || !isJSIdentByte(doc[pos-1])
		end := pos + len(direct)
		rightOK := end == len(doc) || !isJSIdentByte(doc[end])
		if leftOK && rightOK {
			return true
		}
		off = pos + 1
	}

	bracePrefix := ns + ".{"
	for off := 0; off < len(doc); {
		idx := strings.Index(doc[off:], bracePrefix)
		if idx < 0 {
			break
		}
		pos := off + idx
		leftOK := pos == 0 || !isJSIdentByte(doc[pos-1])
		if leftOK {
			start := pos + len(bracePrefix)
			if closeIdx := strings.IndexByte(doc[start:], '}'); closeIdx >= 0 {
				for _, part := range strings.Split(doc[start:start+closeIdx], ",") {
					if strings.TrimSpace(part) == method {
						return true
					}
				}
			}
		}
		off = pos + 1
	}
	return false
}

func parseSignatureParams(t *testing.T, docName, content, toolName string, re *regexp.Regexp) map[string]bool {
	t.Helper()
	allMatches := re.FindAllStringSubmatch(content, -1)
	if len(allMatches) != 1 || len(allMatches[0]) != 2 {
		t.Fatalf("%s expected exactly 1 signature match for %s, got %d", docName, toolName, len(allMatches))
	}
	params := make(map[string]bool)
	for _, raw := range strings.Split(allMatches[0][1], ",") {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			continue
		}
		optional := strings.HasSuffix(tok, "?")
		name := strings.TrimSuffix(tok, "?")
		if name == "" {
			t.Fatalf("%s %s signature has malformed parameter %q", docName, toolName, tok)
		}
		if _, dup := params[name]; dup {
			t.Errorf("%s %s signature lists duplicate parameter %q", docName, toolName, name)
		}
		params[name] = optional
	}
	return params
}

func parsePolicySignatureParams(t *testing.T, docName, content, toolName string) map[string]bool {
	t.Helper()
	re := regexp.MustCompile(`Default to ` + "`" + regexp.QuoteMeta(toolName) + `\(\{\s*([^}]+)\s*\}\)` + "`")
	return parseSignatureParams(t, docName, content, toolName, re)
}

func parseWorktreeSignatureParams(t *testing.T, docName, content, toolName string) map[string]bool {
	t.Helper()
	re := regexp.MustCompile(`(?m)^[ \t]+` + regexp.QuoteMeta(toolName) + `\(\{\s*([^}]+)\s*\}\)[ \t]*$`)
	return parseSignatureParams(t, docName, content, toolName, re)
}

func TestPolicySignaturesMatchSchemasContract(t *testing.T) {
	schemas := map[string]map[string]any{
		"code_read": mcpschema.CodeReadInputSchema(),
		"code_exec": mcpschema.CodeExecInputSchema(),
	}

	type sigSource struct {
		name    string
		content string
		parse   func(t *testing.T, docName, content, toolName string) map[string]bool
	}

	var sources []sigSource
	for _, docName := range []string{"README.md", "AGENTS.md"} {
		raw, err := os.ReadFile(docName)
		if err != nil {
			t.Fatalf("read %s: %v", docName, err)
		}
		sources = append(sources, sigSource{
			name:    docName,
			content: string(raw),
			parse:   parsePolicySignatureParams,
		})
	}
	sources = append(sources, sigSource{
		name:    "WorktreeArmPrompt(codemode)",
		content: bench.WorktreeArmPrompt("codemode", "/workspace/wt", "task"),
		parse:   parseWorktreeSignatureParams,
	})

	for _, src := range sources {
		for toolName, schema := range schemas {
			props, _ := schema["properties"].(map[string]any)
			requiredSet := make(map[string]bool)
			if reqs, ok := schema["required"].([]string); ok {
				for _, r := range reqs {
					requiredSet[r] = true
				}
			}

			params := src.parse(t, src.name, src.content, toolName)
			for prop := range props {
				optional, ok := params[prop]
				if !ok {
					t.Errorf("%s %s signature is missing schema property %q", src.name, toolName, prop)
					continue
				}
				wantOptional := !requiredSet[prop]
				if optional != wantOptional {
					t.Errorf("%s %s signature parameter %q optional=%v, want %v", src.name, toolName, prop, optional, wantOptional)
				}
			}
			for param := range params {
				if _, ok := props[param]; !ok {
					t.Errorf("%s %s signature advertises unknown property %q not in schema", src.name, toolName, param)
				}
			}
		}
	}
}

func expectedSchemaTypeForGoType(t *testing.T, fieldName string, typ reflect.Type) string {
	t.Helper()
	if fieldName == "files" {
		return "array"
	}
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
	case reflect.Slice:
		return "array"
	default:
		t.Fatalf("unsupported ExecRequest field %q type %s in schema contract test", fieldName, typ)
		return ""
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
		switch fun := call.Fun.(type) {
		case *ast.SelectorExpr:
			if pkgIdent, ok := fun.X.(*ast.Ident); ok {
				switch pkgIdent.Name {
				case "flag", "fs":
					if argIdx, isFlagDef := flagValueFuncs[fun.Sel.Name]; isFlagDef && len(call.Args) > argIdx {
						if lit, ok := call.Args[argIdx].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if name, err := strconv.Unquote(lit.Value); err == nil && name != "" {
								flagSet["-"+name] = true
							}
						}
					}
				case "os":
					if fun.Sel.Name == "Getenv" && len(call.Args) == 1 {
						if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if name, err := strconv.Unquote(lit.Value); err == nil && strings.HasPrefix(name, "CODE_MODE_") {
								envSet[name] = true
							}
						}
					}
				}
			}
		case *ast.Ident:
			if fun.Name == "getenv" && len(call.Args) == 1 {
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
