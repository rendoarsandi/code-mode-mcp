package main

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/dop251/goja"
)

func TestLazyHostAPIDefersMethodWrapping(t *testing.T) {
	vm := newConfiguredVM()
	holder := &sandboxHolder{}
	getSB := func() *sandbox { return holder.require(vm) }

	obj, h := newLazyHostAPIPair(vm, getSB, fsReadOnlyDescriptor)
	if h.cache != nil {
		t.Fatalf("expected nil cache before any Get, got len=%d", len(h.cache))
	}

	// Introspection (Has and Keys) must not trigger vm.ToValue wrapping.
	if !h.Has("read") {
		t.Fatal("expected Has(\"read\") to be true")
	}
	if h.Has("write") {
		t.Fatal("expected Has(\"write\") to be false in read-only fs descriptor")
	}
	keys := h.Keys()
	if !slices.Contains(keys, "read") || slices.Contains(keys, "write") {
		t.Fatalf("unexpected read-only fs keys: %v", keys)
	}
	if h.cache != nil {
		t.Fatalf("expected nil cache after Has and Keys, got len=%d", len(h.cache))
	}

	// First Get wraps only the requested method and caches it.
	v1 := obj.Get("read")
	if v1 == nil || goja.IsUndefined(v1) {
		t.Fatal("expected non-undefined fs.read")
	}
	if len(h.cache) != 1 {
		t.Fatalf("expected exactly 1 cached method after accessing fs.read, got %d", len(h.cache))
	}
	v2 := obj.Get("read")
	if !v1.StrictEquals(v2) {
		t.Fatal("expected repeated Get(\"read\") to return identical cached goja.Value")
	}

	// Unknown and excluded methods return nil without populating cache.
	if got := h.Get("write"); got != nil {
		t.Fatalf("expected nil for excluded write method, got %v", got)
	}
	if len(h.cache) != 1 {
		t.Fatalf("expected cache size to remain 1, got %d", len(h.cache))
	}
}

func TestLazyHostAPIConsoleSharedAliasesAvoidCacheAllocation(t *testing.T) {
	vm := newConfiguredVM()
	holder := &sandboxHolder{}
	getSB := func() *sandbox { return holder.require(vm) }

	printVal := vm.ToValue(func(call goja.FunctionCall) goja.Value { return goja.Undefined() })
	h := &lazyHostAPI{
		vm:        vm,
		getSB:     getSB,
		desc:      consoleDescriptor,
		sharedVal: printVal,
	}
	for _, alias := range []string{"log", "info", "warn", "error"} {
		got := h.Get(alias)
		if !got.StrictEquals(printVal) {
			t.Fatalf("expected console.%s to strictly equal shared printVal", alias)
		}
	}
	if h.cache != nil {
		t.Fatalf("expected shared console aliases not to allocate cache, got len=%d", len(h.cache))
	}
}

func TestLazyHostAPINamespaceSemanticsStatelessAndPersistent(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "sample.txt"), "lazy-ok\n")

	prev := setGlobalNetPolicy(&netPolicy{Enabled: true})
	defer setGlobalNetPolicy(prev)

	allowTrue := true
	checkScript := `
		var allNamespaces = {
			fs: fs,
			console: console,
			out: out,
			session: session,
			git: git,
			zip: zip,
			net: net,
			sh: sh
		};
		var report = {};
		for (var name in allNamespaces) {
			var ns = allNamespaces[name];
			var origKeys = Object.keys(ns);
			var firstKey = origKeys[0];
			var origFn = ns[firstKey];

			// typeof, in, hasOwnProperty, reference equality
			var typeofOk = (typeof ns === "object");
			var inOk = (firstKey in ns) && ns.hasOwnProperty(firstKey) && !("nonexistentProp" in ns);
			var refEqOk = (typeof origFn === "function") && (ns[firstKey] === origFn);

			// Set custom property + Set undefined property
			ns._custom = 42;
			ns._undef = undefined;
			var customSetOk = (ns._custom === 42) && ("_custom" in ns) &&
				(Object.keys(ns).indexOf("_custom") !== -1) &&
				("_undef" in ns) && (ns._undef === undefined) &&
				(Object.keys(ns).indexOf("_undef") !== -1);

			// Delete custom properties
			delete ns._custom;
			delete ns._undef;
			var customDelOk = !("_custom" in ns) && (ns._custom === undefined) &&
				(Object.keys(ns).indexOf("_custom") === -1) &&
				!("_undef" in ns) && (Object.keys(ns).indexOf("_undef") === -1);

			// Override standard method without duplicating key
			ns[firstKey] = "overridden";
			var keysAfterOverride = Object.keys(ns);
			var overrideCount = keysAfterOverride.filter(function(k) { return k === firstKey; }).length;
			var overrideOk = (ns[firstKey] === "overridden") && (overrideCount === 1);

			// Delete standard method
			delete ns[firstKey];
			var delStdOk = !(firstKey in ns) && (ns[firstKey] === undefined) &&
				(Object.keys(ns).indexOf(firstKey) === -1);

			// Re-assign deleted standard method (restore original)
			ns[firstKey] = origFn;
			var keysAfterRestore = Object.keys(ns);
			var restoreCount = keysAfterRestore.filter(function(k) { return k === firstKey; }).length;
			var restoreOk = (firstKey in ns) && (ns[firstKey] === origFn) && (restoreCount === 1);

			report[name] = {
				typeofOk: typeofOk,
				inOk: inOk,
				refEqOk: refEqOk,
				customSetOk: customSetOk,
				customDelOk: customDelOk,
				overrideOk: overrideOk,
				delStdOk: delStdOk,
				restoreOk: restoreOk,
				keyCount: origKeys.length
			};
		}
		report;
	`

	for _, tc := range []struct {
		name      string
		sessionID string
	}{
		{name: "stateless", sessionID: ""},
		{name: "persistent", sessionID: "lazy-semantics-" + t.Name()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runCodeExec(ExecRequest{
				Cwd:        dir,
				ReadOnly:   false,
				AllowShell: &allowTrue,
				SessionId:  tc.sessionID,
				Code:       checkScript,
			})
			if res.Error != "" {
				t.Fatalf("%s failed: %s", tc.name, res.Error)
			}
			rep := res.Result.(map[string]any)
			for _, ns := range []string{"fs", "console", "out", "session", "git", "zip", "net", "sh"} {
				m, ok := rep[ns].(map[string]any)
				if !ok {
					t.Fatalf("%s: missing report for %s", tc.name, ns)
				}
				for _, field := range []string{"typeofOk", "inOk", "refEqOk", "customSetOk", "customDelOk", "overrideOk", "delStdOk", "restoreOk"} {
					if m[field] != true {
						t.Errorf("%s: namespace %s failed %s: %+v", tc.name, ns, field, m)
					}
				}
			}
		})
	}
}

func TestLazyHostAPIReadOnlyAndStatelessIntrospection(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "main.go"), "package main\n")

	prev := setGlobalNetPolicy(nil)
	defer setGlobalNetPolicy(prev)

	res := runCodeExec(ExecRequest{
		Cwd:      dir,
		ReadOnly: true,
		Code: `({
			content: fs.read("main.go").trim(),
			fsType: typeof fs,
			gitType: typeof git,
			zipType: typeof zip,
			consoleType: typeof console,
			outType: typeof out,
			sessionType: typeof session,
			shType: typeof sh,
			dollarType: typeof $,
			netType: typeof net,
			readInFs: "read" in fs,
			writeInFs: "write" in fs,
			editInFs: "edit" in fs,
			replaceAllInFs: "replaceAll" in fs,
			editLinesInFs: "editLines" in fs,
			commitInFs: "commit" in fs,
			revertInFs: "revert" in fs,
			writeType: typeof fs.write,
			editType: typeof fs.edit,
			replaceAllType: typeof fs.replaceAll,
			editLinesType: typeof fs.editLines,
			commitType: typeof fs.commit,
			revertType: typeof fs.revert,
			fsKeys: Object.keys(fs),
			sessionVars: session.vars()
		})`,
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	m := res.Result.(map[string]any)
	if m["content"] != "package main" {
		t.Fatalf("unexpected fs.read output: %v", m["content"])
	}
	for _, k := range []string{"fsType", "gitType", "zipType", "consoleType", "outType", "sessionType"} {
		if m[k] != "object" {
			t.Errorf("expected %s === object, got %v", k, m[k])
		}
	}
	for _, k := range []string{"shType", "dollarType", "netType", "writeType", "editType", "replaceAllType", "editLinesType", "commitType", "revertType"} {
		if m[k] != "undefined" {
			t.Errorf("expected %s === undefined, got %v", k, m[k])
		}
	}
	if m["readInFs"] != true {
		t.Errorf("expected 'read' in fs to be true")
	}
	for _, k := range []string{"writeInFs", "editInFs", "replaceAllInFs", "editLinesInFs", "commitInFs", "revertInFs"} {
		if m[k] != false {
			t.Errorf("expected %s === false, got %v", k, m[k])
		}
	}
	fsKeys := m["fsKeys"].([]any)
	excluded := map[string]bool{"edit": true, "replaceAll": true, "editLines": true, "write": true, "commit": true, "revert": true}
	for _, k := range fsKeys {
		if excluded[k.(string)] {
			t.Errorf("read-only Object.keys(fs) leaked write method %q", k)
		}
	}
	if vars := m["sessionVars"].([]any); len(vars) != 0 {
		t.Errorf("expected empty session.vars(), got %#v", vars)
	}
}

func TestLazyHostAPIPersistentIdentityAndSavedRefAcrossTurns(t *testing.T) {
	dir := t.TempDir()
	mustWriteFile(t, filepath.Join(dir, "hello.txt"), "turn-content\n")
	sid := "lazy-identity-" + t.Name()

	r1 := runCodeExec(ExecRequest{
		Cwd:       dir,
		ReadOnly:  true,
		SessionId: sid,
		Code: `
			globalThis._origFs = fs;
			globalThis._origRead = fs.read;
			fs.read("hello.txt").trim();
		`,
	})
	if r1.Error != "" || r1.Result != "turn-content" {
		t.Fatalf("turn 1 failed: err=%q res=%v", r1.Error, r1.Result)
	}

	r2 := runCodeExec(ExecRequest{
		Cwd:       dir,
		ReadOnly:  true,
		SessionId: sid,
		Code: `({
			sameFs: fs === globalThis._origFs,
			sameRead: fs.read === globalThis._origRead,
			savedCall: globalThis._origRead("hello.txt").trim()
		})`,
	})
	if r2.Error != "" {
		t.Fatalf("turn 2 failed: %s", r2.Error)
	}
	m := r2.Result.(map[string]any)
	if m["sameFs"] != true || m["sameRead"] != true || m["savedCall"] != "turn-content" {
		t.Fatalf("unexpected turn 2 identity result: %+v", m)
	}
}
