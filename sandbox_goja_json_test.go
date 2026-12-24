package main

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestToJSJSONValue_StructTagsAndTypes(t *testing.T) {
	type nestedItem struct {
		ID   int    `json:"id"`
		Note string `json:"note,omitempty"`
	}
	type embeddedMeta struct {
		Promoted string `json:"promoted,omitempty"`
		Shadowed string `json:"shadowed"`
	}
	type embeddedPtrMeta struct {
		PtrPromoted string `json:"ptrPromoted,omitempty"`
	}
	type fullSample struct {
		embeddedMeta
		*embeddedPtrMeta
		Shadowed    string          `json:"shadowed"`
		ReqStr      string          `json:"reqStr"`
		ReqBool     bool            `json:"reqBool"`
		ReqInt      int             `json:"reqInt"`
		OptStr      string          `json:"optStr,omitempty"`
		OptBool     bool            `json:"optBool,omitempty"`
		OptInt      int             `json:"optInt,omitempty"`
		OptUint     uint64          `json:"optUint,omitempty"`
		OptFloat    float64         `json:"optFloat,omitempty"`
		OptSlice    []int           `json:"optSlice,omitempty"`
		OptMap      map[string]any  `json:"optMap,omitempty"`
		OptPtr      *int            `json:"optPtr,omitempty"`
		ReqPtr      *int            `json:"reqPtr"`
		ReqSlice    []int           `json:"reqSlice"`
		Ignored     string          `json:"-"`
		LiteralDash string          `json:"-,"`
		Child       nestedItem      `json:"child"`
		ChildPtr    *nestedItem     `json:"childPtr,omitempty"`
		Items       []nestedItem    `json:"items,omitempty"`
		ItemPtrs    []*nestedItem   `json:"itemPtrs,omitempty"`
		unexported  string
	}

	vm := newConfiguredVM()
	runCheck := func(t *testing.T, v any, expr string) {
		t.Helper()
		if err := vm.Set("v", toJSJSONValue(vm, v)); err != nil {
			t.Fatalf("vm.Set: %v", err)
		}
		res, err := vm.RunString(expr)
		if err != nil {
			t.Fatalf("JS error in %s: %v", expr, err)
		}
		if !res.ToBoolean() {
			t.Fatalf("JS assertion failed: %s", expr)
		}
	}

	t.Run("nil_pointer_returns_null", func(t *testing.T) {
		var p *fullSample
		runCheck(t, p, `v === null && JSON.stringify(v) === "null"`)
	})

	t.Run("zero_valued_omitempty_omitted_and_required_kept", func(t *testing.T) {
		sample := fullSample{
			embeddedMeta: embeddedMeta{Shadowed: "inner"},
			Shadowed:     "outer",
			ReqSlice:     []int{},
			Ignored:      "secret",
			LiteralDash:  "dash-val",
			unexported:   "private",
		}
		runCheck(t, sample, `
			v.shadowed === "outer" &&
			v.reqStr === "" &&
			v.reqBool === false &&
			v.reqInt === 0 &&
			v.reqPtr === null &&
			Array.isArray(v.reqSlice) && v.reqSlice.length === 0 &&
			v["-"] === "dash-val" &&
			!("ignored" in v) && !("Ignored" in v) &&
			!("unexported" in v) &&
			!("promoted" in v) &&
			!("ptrPromoted" in v) &&
			!("optStr" in v) &&
			!("optBool" in v) &&
			!("optInt" in v) &&
			!("optUint" in v) &&
			!("optFloat" in v) &&
			!("optSlice" in v) &&
			!("optMap" in v) &&
			!("optPtr" in v) &&
			!("childPtr" in v) &&
			!("items" in v) &&
			!("itemPtrs" in v) &&
			v.child.id === 0 &&
			!("note" in v.child) &&
			Object.keys(v.child).join(",") === "id" &&
			Object.keys({...v}).indexOf("optStr") === -1
		`)
	})

	t.Run("populated_fields_and_non_nil_zero_pointer_kept", func(t *testing.T) {
		zeroInt := 0
		sample := &fullSample{
			embeddedMeta:    embeddedMeta{Promoted: "hi", Shadowed: "inner"},
			embeddedPtrMeta: &embeddedPtrMeta{PtrPromoted: "ptr-hi"},
			Shadowed:        "outer",
			OptStr:          "hello",
			OptBool:         true,
			OptInt:          -7,
			OptUint:         42,
			OptFloat:        3.5,
			OptSlice:        []int{1, 2},
			OptMap:          map[string]any{"k": "v"},
			OptPtr:          &zeroInt, // non-nil pointer to 0 must NOT be omitted (encoding/json rule)
			Child:           nestedItem{ID: 1, Note: "n1"},
			ChildPtr:        &nestedItem{ID: 2},
			Items:           []nestedItem{{ID: 3}, {ID: 4, Note: "n4"}},
			ItemPtrs:        []*nestedItem{nil, {ID: 5, Note: "n5"}},
		}
		runCheck(t, sample, `
			v.promoted === "hi" &&
			v.ptrPromoted === "ptr-hi" &&
			v.shadowed === "outer" &&
			v.optStr === "hello" &&
			v.optBool === true &&
			v.optInt === -7 &&
			v.optUint === 42 &&
			v.optFloat === 3.5 &&
			Array.isArray(v.optSlice) && v.optSlice.length === 2 && v.optSlice[1] === 2 &&
			v.optMap.k === "v" &&
			("optPtr" in v) && v.optPtr === 0 &&
			v.child.id === 1 && v.child.note === "n1" &&
			v.childPtr.id === 2 && !("note" in v.childPtr) &&
			v.items.length === 2 && !("note" in v.items[0]) && v.items[1].note === "n4" &&
			v.itemPtrs.length === 2 && v.itemPtrs[0] === null && v.itemPtrs[1].note === "n5"
		`)
	})

	t.Run("concurrent_plan_cache_access", func(t *testing.T) {
		type concurrentStruct struct {
			A string `json:"a"`
			B string `json:"b,omitempty"`
		}
		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				localVM := newConfiguredVM()
				val := toJSJSONValue(localVM, concurrentStruct{A: "ok"})
				obj := val.ToObject(localVM)
				if obj.Get("a").String() != "ok" {
					t.Errorf("unexpected field a: %v", obj.Get("a"))
				}
				if obj.Get("b") != nil {
					t.Errorf("expected b omitted, got %v", obj.Get("b"))
				}
			}()
		}
		wg.Wait()
	})
}

func TestGojaBoundaryOmitemptyInspectionAndPopulatedFields(t *testing.T) {
	dir := t.TempDir()
	src := strings.Join([]string{
		"package demo",
		"",
		"type Svc struct{}",
		"",
		"func Alpha() int {",
		"\treturn 1",
		"}",
		"",
		"func (s *Svc) Beta(x int) int {",
		"\treturn Alpha() + x",
		"}",
		"",
		"func CallerTop() int {",
		"\treturn Alpha()",
		"}",
		"",
		"var topLevelCall = Alpha()",
		"",
	}, "\n")
	mustWriteFile(t, filepath.Join(dir, "sample.go"), src)
	mustWriteFile(t, filepath.Join(dir, "top.js"), "Alpha();\n")
	mustWriteFile(t, filepath.Join(dir, "demo.smali"), ".class public Ldemo/Foo;\n.super Ljava/lang/Object;\n\n.method public bar(I)V\n    .locals 1\n    const-string v0, \"SMALI_HIT\"\n    return-void\n.end method\n")

	// Helper JS function that inspects JSON.stringify, Object.keys, 'k' in obj, and {...obj}.
	res := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: `
function inspect(item) {
  var spread = Object.assign({}, item);
  var spreadKeys = Object.keys({...item});
  return {
    json: JSON.stringify(item),
    keys: Object.keys(item),
    spreadKeys: spreadKeys,
    assignKeys: Object.keys(spread),
    raw: item
  };
}

var rfSingle = fs.readFn("sample.go", "Alpha");
var rfMethod = fs.readFn("sample.go", "Beta");
var rfSmali = fs.readFn("demo.smali", "bar");
var rfMissing = fs.readFn("sample.go", "Alph");
var rfBatch = fs.readFn("sample.go", ["Alpha", "Beta"]);
var rfAt = fs.readFnAt("sample.go", 6);
var rfTrunc = fs.readFn("sample.go", "Beta", 1);

var gfTop = fs.grepFn("return 1", "*.go")[0];
var gfMethod = fs.grepFn("Alpha\\(\\) \\+ x", "*.go")[0];
var gfSmali = fs.grepFn("SMALI_HIT", "*.smali")[0];

var shDefault = fs.findSymbol("Alpha", "*.go")[0];
var shMethodWithText = fs.findSymbol("Beta", "*.go", { includeText: true, maxLines: 1 })[0];
var shSmali = fs.findSymbol("bar", "*.smali")[0];

var rmOk = fs.readMany(["sample.go"])[0];
var rmTrunc = fs.readMany(["sample.go"], { maxBytesPerFile: 12 })[0];
var rmErr = fs.readMany(["missing.go"])[0];

var gmPlain = fs.grepMany(["return 1"], "*.go")[0];
var gmNamedTrunc = fs.grepMany([{ pattern: "Alpha", name: "alphaHits", maxHits: 1 }], "*.go")[0];

var callersDefault = fs.callers("Alpha", "{*.go,*.js}");
var callerTop = callersDefault.find(function(c) { return c.caller === "<top-level>"; });
var callersWithText = fs.callers("Alpha", "*.go", { includeText: true });
var callerMethod = callersWithText.find(function(c) { return c.caller === "Beta"; });

// Also check 'in' operator directly in JS.
var inChecks = {
  rfSingleReceiver: "receiver" in rfSingle,
  rfSingleTruncated: "truncated" in rfSingle,
  rfSingleMatches: "matches" in rfSingle,
  rfMethodReceiver: "receiver" in rfMethod,
  rfMethodSignature: "signature" in rfMethod,
  rfSmaliSignature: "signature" in rfSmali,
  gfSmaliSignature: "signature" in gfSmali,
  shSmaliSignature: "signature" in shSmali,
  rfAtReceiver: "receiver" in rfAt,
  rfBatch0Receiver: "receiver" in rfBatch[0],
  rfBatch1Receiver: "receiver" in rfBatch[1],
  gfTopReceiver: "receiver" in gfTop,
  gfTopTruncated: "truncated" in gfTop,
  gfMethodReceiver: "receiver" in gfMethod,
  shDefaultReceiver: "receiver" in shDefault,
  shDefaultSignature: "signature" in shDefault,
  shDefaultText: "text" in shDefault,
  shDefaultTruncated: "truncated" in shDefault,
  shMethodText: "text" in shMethodWithText,
  shMethodTruncated: "truncated" in shMethodWithText,
  rmOkError: "error" in rmOk,
  rmOkTruncated: "truncated" in rmOk,
  rmErrSize: "size" in rmErr,
  rmErrText: "text" in rmErr,
  rmErrError: "error" in rmErr,
  gmPlainName: "name" in gmPlain,
  gmPlainTruncated: "truncated" in gmPlain,
  gmPlainSkipped: "skippedLargeFiles" in gmPlain,
  gmNamedName: "name" in gmNamedTrunc,
  gmNamedTruncated: "truncated" in gmNamedTrunc,
  callerTopReceiver: "receiver" in callerTop,
  callerTopText: "text" in callerTop,
  callerMethodReceiver: "receiver" in callerMethod,
  callerMethodText: "text" in callerMethod
};

console.log(callerTop);

({
  rfSingle: inspect(rfSingle),
  rfMethod: inspect(rfMethod),
  rfSmali: inspect(rfSmali),
  rfMissing: inspect(rfMissing),
  rfBatch0: inspect(rfBatch[0]),
  rfAt: inspect(rfAt),
  rfTrunc: inspect(rfTrunc),
  gfTop: inspect(gfTop),
  gfMethod: inspect(gfMethod),
  gfSmali: inspect(gfSmali),
  shDefault: inspect(shDefault),
  shMethodWithText: inspect(shMethodWithText),
  shSmali: inspect(shSmali),
  rmOk: inspect(rmOk),
  rmTrunc: inspect(rmTrunc),
  rmErr: inspect(rmErr),
  gmPlain: inspect(gmPlain),
  gmNamedTrunc: inspect(gmNamedTrunc),
  callerTop: inspect(callerTop),
  callerMethod: inspect(callerMethod),
  inChecks: inChecks
});
`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}

	// Verify console.log (formatJSVal) produced compact JSON with no HTML escaping of "<top-level>".
	if !strings.Contains(res.Stdout, `"caller":"<top-level>"`) {
		t.Fatalf("expected unescaped <top-level> in console.log output, got: %s", res.Stdout)
	}
	if strings.Contains(res.Stdout, `"receiver"`) || strings.Contains(res.Stdout, `"text"`) {
		t.Fatalf("expected omitted receiver/text in console.log output, got: %s", res.Stdout)
	}

	root := res.Result.(map[string]any)
	inChecks := root["inChecks"].(map[string]any)
	wantIn := map[string]bool{
		"rfSingleReceiver":     false,
		"rfSingleTruncated":    false,
		"rfSingleMatches":      false,
		"rfMethodReceiver":     true,
		"rfMethodSignature":    false,
		"rfSmaliSignature":     true,
		"gfSmaliSignature":     true,
		"shSmaliSignature":     true,
		"rfAtReceiver":         false,
		"rfBatch0Receiver":     false,
		"rfBatch1Receiver":     true,
		"gfTopReceiver":        false,
		"gfTopTruncated":       false,
		"gfMethodReceiver":     true,
		"shDefaultReceiver":    false,
		"shDefaultSignature":   false,
		"shDefaultText":        false,
		"shDefaultTruncated":   false,
		"shMethodText":         true,
		"shMethodTruncated":    true,
		"rmOkError":            false,
		"rmOkTruncated":        false,
		"rmErrSize":            false,
		"rmErrText":            false,
		"rmErrError":           true,
		"gmPlainName":          false,
		"gmPlainTruncated":     false,
		"gmPlainSkipped":       false,
		"gmNamedName":          true,
		"gmNamedTruncated":     true,
		"callerTopReceiver":    false,
		"callerTopText":        false,
		"callerMethodReceiver": true,
		"callerMethodText":     true,
	}
	for k, want := range wantIn {
		got, _ := inChecks[k].(bool)
		if got != want {
			t.Errorf("inChecks[%s] = %v, want %v", k, got, want)
		}
	}

	assertInspect := func(label string, absent, present []string) map[string]any {
		t.Helper()
		entry := root[label].(map[string]any)
		jsonStr := entry["json"].(string)
		var parsed map[string]any
		if err := json.Unmarshal([]byte(jsonStr), &parsed); err != nil {
			t.Fatalf("%s: invalid JSON %q: %v", label, jsonStr, err)
		}
		toStrings := func(v any) []string {
			arr := v.([]any)
			out := make([]string, len(arr))
			for i, s := range arr {
				out[i] = s.(string)
			}
			return out
		}
		keys := toStrings(entry["keys"])
		spreadKeys := toStrings(entry["spreadKeys"])
		assignKeys := toStrings(entry["assignKeys"])

		for _, k := range absent {
			if _, ok := parsed[k]; ok {
				t.Errorf("%s: JSON.stringify should omit %q, got %s", label, k, jsonStr)
			}
			if slices.Contains(keys, k) {
				t.Errorf("%s: Object.keys should omit %q, got %v", label, k, keys)
			}
			if slices.Contains(spreadKeys, k) {
				t.Errorf("%s: object spread should omit %q, got %v", label, k, spreadKeys)
			}
			if slices.Contains(assignKeys, k) {
				t.Errorf("%s: Object.assign should omit %q, got %v", label, k, assignKeys)
			}
		}
		for _, k := range present {
			if _, ok := parsed[k]; !ok {
				t.Errorf("%s: JSON.stringify should include %q, got %s", label, k, jsonStr)
			}
			if !slices.Contains(keys, k) {
				t.Errorf("%s: Object.keys should include %q, got %v", label, k, keys)
			}
			if !slices.Contains(spreadKeys, k) {
				t.Errorf("%s: object spread should include %q, got %v", label, k, spreadKeys)
			}
		}
		return entry["raw"].(map[string]any)
	}

	assertInspect("rfSingle",
		[]string{"receiver", "signature", "truncated", "matches", "suggestions"},
		[]string{"found", "file", "symbol", "startLine", "endLine", "text"},
	)
	rfMethodRaw := assertInspect("rfMethod",
		[]string{"signature", "truncated", "matches", "suggestions"},
		[]string{"found", "file", "symbol", "receiver", "startLine", "endLine", "text"},
	)
	if rfMethodRaw["receiver"] != "*Svc" {
		t.Errorf("rfMethod receiver = %#v, want *Svc", rfMethodRaw["receiver"])
	}
	rfSmaliRaw := assertInspect("rfSmali",
		[]string{"receiver", "truncated", "matches", "suggestions"},
		[]string{"found", "file", "symbol", "signature", "startLine", "endLine", "text"},
	)
	if rfSmaliRaw["signature"] != "(I)V" {
		t.Errorf("rfSmali signature = %#v, want (I)V", rfSmaliRaw["signature"])
	}
	assertInspect("rfMissing",
		[]string{"receiver", "signature", "startLine", "endLine", "truncated", "text", "matches"},
		[]string{"found", "file", "symbol", "suggestions"},
	)
	assertInspect("rfBatch0",
		[]string{"receiver", "signature", "truncated", "matches", "suggestions"},
		[]string{"found", "file", "symbol", "startLine", "endLine", "text"},
	)
	assertInspect("rfAt",
		[]string{"receiver", "signature", "truncated", "matches", "suggestions"},
		[]string{"found", "file", "symbol", "startLine", "endLine", "text"},
	)
	rfTruncRaw := assertInspect("rfTrunc",
		[]string{"signature", "matches", "suggestions"},
		[]string{"found", "file", "symbol", "receiver", "truncated", "text"},
	)
	if rfTruncRaw["truncated"] != true {
		t.Errorf("rfTrunc truncated = %#v, want true", rfTruncRaw["truncated"])
	}

	assertInspect("gfTop",
		[]string{"receiver", "signature", "truncated"},
		[]string{"found", "file", "symbol", "startLine", "endLine", "hitLines", "text"},
	)
	gfMethodRaw := assertInspect("gfMethod",
		[]string{"signature", "truncated"},
		[]string{"found", "file", "symbol", "receiver", "startLine", "endLine", "hitLines", "text"},
	)
	if gfMethodRaw["receiver"] != "*Svc" {
		t.Errorf("gfMethod receiver = %#v, want *Svc", gfMethodRaw["receiver"])
	}
	gfSmaliRaw := assertInspect("gfSmali",
		[]string{"receiver", "truncated"},
		[]string{"found", "file", "symbol", "signature", "startLine", "endLine", "hitLines", "text"},
	)
	if gfSmaliRaw["signature"] != "(I)V" {
		t.Errorf("gfSmali signature = %#v, want (I)V", gfSmaliRaw["signature"])
	}

	assertInspect("shDefault",
		[]string{"receiver", "signature", "truncated", "text"},
		[]string{"file", "name", "kind", "line", "endLine"},
	)
	shMethodRaw := assertInspect("shMethodWithText",
		[]string{"signature"},
		[]string{"file", "name", "kind", "receiver", "line", "endLine", "truncated", "text"},
	)
	if shMethodRaw["receiver"] != "*Svc" || shMethodRaw["truncated"] != true {
		t.Errorf("shMethodWithText mismatch: %#v", shMethodRaw)
	}
	shSmaliRaw := assertInspect("shSmali",
		[]string{"receiver", "truncated", "text"},
		[]string{"file", "name", "kind", "signature", "line", "endLine"},
	)
	if shSmaliRaw["signature"] != "(I)V" {
		t.Errorf("shSmali signature = %#v, want (I)V", shSmaliRaw["signature"])
	}

	assertInspect("rmOk",
		[]string{"error", "truncated"},
		[]string{"path", "exists", "size", "lines", "startLine", "endLine", "text"},
	)
	rmTruncRaw := assertInspect("rmTrunc",
		[]string{"error"},
		[]string{"path", "exists", "size", "lines", "startLine", "endLine", "text", "truncated"},
	)
	if rmTruncRaw["truncated"] != true {
		t.Errorf("rmTrunc truncated = %#v, want true", rmTruncRaw["truncated"])
	}
	rmErrRaw := assertInspect("rmErr",
		[]string{"size", "lines", "startLine", "endLine", "text", "truncated"},
		[]string{"path", "exists", "error"},
	)
	if s, _ := rmErrRaw["error"].(string); s == "" {
		t.Errorf("rmErr expected non-empty error, got %#v", rmErrRaw)
	}

	assertInspect("gmPlain",
		[]string{"name", "truncated", "skippedLargeFiles"},
		[]string{"pattern", "count", "hits"},
	)
	gmNamedRaw := assertInspect("gmNamedTrunc",
		[]string{"skippedLargeFiles"},
		[]string{"pattern", "name", "count", "truncated", "hits"},
	)
	if gmNamedRaw["name"] != "alphaHits" || gmNamedRaw["truncated"] != true {
		t.Errorf("gmNamedTrunc mismatch: %#v", gmNamedRaw)
	}

	assertInspect("callerTop",
		[]string{"receiver", "text"},
		[]string{"file", "caller", "startLine", "endLine", "hitLines", "snippets"},
	)
	callerMethodRaw := assertInspect("callerMethod",
		nil,
		[]string{"file", "caller", "receiver", "startLine", "endLine", "hitLines", "snippets", "text"},
	)
	if callerMethodRaw["receiver"] != "*Svc" {
		t.Errorf("callerMethod receiver = %#v, want *Svc", callerMethodRaw["receiver"])
	}

	// Verify sh.jobs() JobSummary omits empty tail and includes populated tail across JSON.stringify, Object.keys, 'tail' in job, and spread.
	jobRes := runCodeExec(ExecRequest{
		Cwd: dir,
		Code: `
var jEmpty = sh.spawn("true");
sh.wait(jEmpty.jobId, 2000);
var jOut = sh.spawn("echo hello-tail");
sh.wait(jOut.jobId, 2000);
var jobs = sh.jobs();
var e = jobs.find(function(x) { return x.id === jEmpty.jobId; });
var o = jobs.find(function(x) { return x.id === jOut.jobId; });
({
  emptyHasTailIn: "tail" in e,
  emptyKeys: Object.keys(e),
  emptySpreadKeys: Object.keys({...e}),
  emptyJSON: JSON.stringify(e),
  outHasTailIn: "tail" in o,
  outKeys: Object.keys(o),
  outSpreadKeys: Object.keys({...o}),
  outJSON: JSON.stringify(o),
  outTail: o.tail
});
`,
	})
	if jobRes.Error != "" {
		t.Fatalf("sh.jobs() test error: %s", jobRes.Error)
	}
	jm := jobRes.Result.(map[string]any)
	if jm["emptyHasTailIn"] != false {
		t.Errorf("expected 'tail' in emptyJob to be false, got %#v", jm["emptyHasTailIn"])
	}
	if strings.Contains(jm["emptyJSON"].(string), `"tail"`) {
		t.Errorf("expected emptyJob JSON to omit tail, got %s", jm["emptyJSON"])
	}
	for _, field := range []string{"emptyKeys", "emptySpreadKeys"} {
		for _, k := range jm[field].([]any) {
			if k.(string) == "tail" {
				t.Errorf("expected %s to omit tail, got %v", field, jm[field])
			}
		}
	}
	if jm["outHasTailIn"] != true {
		t.Errorf("expected 'tail' in outJob to be true, got %#v", jm["outHasTailIn"])
	}
	if !strings.Contains(jm["outJSON"].(string), `"tail"`) || !strings.Contains(jm["outTail"].(string), "hello-tail") {
		t.Errorf("expected outJob tail to contain hello-tail, got json=%s tail=%#v", jm["outJSON"], jm["outTail"])
	}
}
