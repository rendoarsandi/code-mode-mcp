package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/dop251/goja"
)

type lazyDynamicView interface {
	goja.DynamicObject
	dynamicObjectUnwrapper
}

type lazyViewCase struct {
	name          string
	newMinimal    func(vm *goja.Runtime) (lazyDynamicView, goja.Value)
	newFull       func(vm *goja.Runtime) (lazyDynamicView, goja.Value)
	minimalKeys   []string
	fullKeys      []string
	absentInMin   []string // optional keys absent in minimal fixture
	deleteBaseKey string   // required key to delete and re-add
	deleteOptKey  string   // optional key present in full fixture to delete (may be empty)
	setOptKey     string   // optional key to set on minimal fixture (may be empty)
	cleanMinCheck func(t *testing.T, exported any)
	cleanFullChk  func(t *testing.T, exported any)
}

func lazyViewCases() []lazyViewCase {
	return []lazyViewCase{
		{
			name: "lazyGrepHit",
			newMinimal: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyGrepHit{vm: vm, item: grepHit{File: "a.go", Line: 10, Text: "func A()"}}
				return v, vm.NewDynamicObject(v)
			},
			newFull: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyGrepHit{vm: vm, item: grepHit{File: "b.go", Line: 20, Text: "func B()"}}
				return v, vm.NewDynamicObject(v)
			},
			minimalKeys:   []string{"file", "line", "text"},
			fullKeys:      []string{"file", "line", "text"},
			deleteBaseKey: "text",
			cleanMinCheck: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(grepHit)
				want := grepHit{File: "a.go", Line: 10, Text: "func A()"}
				if !ok || got != want {
					t.Fatalf("clean unwrap = %#v, want %#v", exported, want)
				}
			},
			cleanFullChk: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(grepHit)
				want := grepHit{File: "b.go", Line: 20, Text: "func B()"}
				if !ok || got != want {
					t.Fatalf("clean unwrap = %#v, want %#v", exported, want)
				}
			},
		},
		{
			name: "lazyGrepManyHit",
			newMinimal: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyGrepManyHit{vm: vm, item: grepManyHit{File: "m.go", Line: 3, Text: "match"}}
				return v, vm.NewDynamicObject(v)
			},
			newFull: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyGrepManyHit{vm: vm, item: grepManyHit{File: "n.go", Line: 4, Text: "other"}}
				return v, vm.NewDynamicObject(v)
			},
			minimalKeys:   []string{"file", "line", "text"},
			fullKeys:      []string{"file", "line", "text"},
			deleteBaseKey: "line",
			cleanMinCheck: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(grepManyHit)
				want := grepManyHit{File: "m.go", Line: 3, Text: "match"}
				if !ok || got != want {
					t.Fatalf("clean unwrap = %#v, want %#v", exported, want)
				}
			},
			cleanFullChk: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(grepManyHit)
				want := grepManyHit{File: "n.go", Line: 4, Text: "other"}
				if !ok || got != want {
					t.Fatalf("clean unwrap = %#v, want %#v", exported, want)
				}
			},
		},
		{
			name: "lazyGrepManyResult",
			newMinimal: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyGrepManyResult{vm: vm, item: grepManyResult{
					Pattern: "foo",
					Count:   0,
					Hits:    nil,
				}}
				return v, vm.NewDynamicObject(v)
			},
			newFull: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyGrepManyResult{vm: vm, item: grepManyResult{
					Pattern:           "foo",
					Name:              "named",
					Count:             1,
					Truncated:         true,
					SkippedLargeFiles: 2,
					Hits:              []grepManyHit{{File: "a.go", Line: 5, Text: "foo()"}},
				}}
				return v, vm.NewDynamicObject(v)
			},
			minimalKeys:   []string{"pattern", "count", "hits"},
			fullKeys:      []string{"pattern", "name", "count", "truncated", "skippedLargeFiles", "hits"},
			absentInMin:   []string{"name", "truncated", "skippedLargeFiles"},
			deleteBaseKey: "count",
			deleteOptKey:  "name",
			setOptKey:     "name",
			cleanMinCheck: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(grepManyResult)
				if !ok || got.Pattern != "foo" || got.Count != 0 || got.Name != "" {
					t.Fatalf("clean minimal unwrap = %#v", exported)
				}
			},
			cleanFullChk: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(grepManyResult)
				if !ok || got.Pattern != "foo" || got.Name != "named" || !got.Truncated || got.SkippedLargeFiles != 2 || len(got.Hits) != 1 {
					t.Fatalf("clean full unwrap = %#v", exported)
				}
			},
		},
		{
			name: "lazySymHit",
			newMinimal: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazySymHit{vm: vm, item: symHit{
					File: "s.go", Name: "Alpha", Kind: "func", Line: 1, EndLine: 5,
				}}
				return v, vm.NewDynamicObject(v)
			},
			newFull: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazySymHit{vm: vm, item: symHit{
					File: "s.go", Name: "Beta", Kind: "method", Receiver: "*Srv",
					Signature: "func (s *Srv) Beta() error", Line: 10, EndLine: 25,
					Truncated: true, Text: "func (s *Srv) Beta() error { return nil }",
				}}
				return v, vm.NewDynamicObject(v)
			},
			minimalKeys:   []string{"file", "name", "kind", "line", "endLine"},
			fullKeys:      []string{"file", "name", "kind", "receiver", "signature", "line", "endLine", "truncated", "text"},
			absentInMin:   []string{"receiver", "signature", "truncated", "text"},
			deleteBaseKey: "kind",
			deleteOptKey:  "signature",
			setOptKey:     "receiver",
			cleanMinCheck: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(symHit)
				want := symHit{File: "s.go", Name: "Alpha", Kind: "func", Line: 1, EndLine: 5}
				if !ok || got != want {
					t.Fatalf("clean minimal unwrap = %#v, want %#v", exported, want)
				}
			},
			cleanFullChk: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(symHit)
				if !ok || got.Receiver != "*Srv" || got.Signature == "" || !got.Truncated || got.Text == "" {
					t.Fatalf("clean full unwrap = %#v", exported)
				}
			},
		},
		{
			name: "lazySymbolInfo",
			newMinimal: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazySymbolInfo{vm: vm, item: symbolInfo{
					Name: "Alpha", Kind: "func", Line: 1, EndLine: 5,
				}}
				return v, vm.NewDynamicObject(v)
			},
			newFull: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazySymbolInfo{vm: vm, item: symbolInfo{
					Name: "Beta", Kind: "method", Receiver: "*Srv",
					Signature: "func (s *Srv) Beta() error", Line: 10, EndLine: 25,
				}}
				return v, vm.NewDynamicObject(v)
			},
			minimalKeys:   []string{"name", "kind", "line", "endLine"},
			fullKeys:      []string{"name", "kind", "receiver", "signature", "line", "endLine"},
			absentInMin:   []string{"receiver", "signature"},
			deleteBaseKey: "kind",
			deleteOptKey:  "signature",
			setOptKey:     "receiver",
			cleanMinCheck: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(symbolInfo)
				want := symbolInfo{Name: "Alpha", Kind: "func", Line: 1, EndLine: 5}
				if !ok || got != want {
					t.Fatalf("clean minimal unwrap = %#v, want %#v", exported, want)
				}
			},
			cleanFullChk: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(symbolInfo)
				want := symbolInfo{
					Name: "Beta", Kind: "method", Receiver: "*Srv",
					Signature: "func (s *Srv) Beta() error", Line: 10, EndLine: 25,
				}
				if !ok || got != want {
					t.Fatalf("clean full unwrap = %#v, want %#v", exported, want)
				}
			},
		},
		{
			name: "lazyCallerEntry",
			newMinimal: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyCallerEntry{vm: vm, item: callerEntry{
					File: "c.go", Caller: "Main", StartLine: 1, EndLine: 9,
					HitLines: nil, Snippets: nil,
				}}
				return v, vm.NewDynamicObject(v)
			},
			newFull: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyCallerEntry{vm: vm, item: callerEntry{
					File: "c.go", Caller: "Handle", Receiver: "*API",
					StartLine: 10, EndLine: 30, HitLines: []int{12, 18},
					Snippets: []string{"doWork()", "finish()"}, Text: "func (a *API) Handle() {}",
				}}
				return v, vm.NewDynamicObject(v)
			},
			minimalKeys:   []string{"file", "caller", "startLine", "endLine", "hitLines", "snippets"},
			fullKeys:      []string{"file", "caller", "receiver", "startLine", "endLine", "hitLines", "snippets", "text"},
			absentInMin:   []string{"receiver", "text"},
			deleteBaseKey: "caller",
			deleteOptKey:  "receiver",
			setOptKey:     "text",
			cleanMinCheck: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(callerEntry)
				if !ok || got.Caller != "Main" || got.Receiver != "" {
					t.Fatalf("clean minimal unwrap = %#v", exported)
				}
			},
			cleanFullChk: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(callerEntry)
				if !ok || got.Receiver != "*API" || got.Text == "" || len(got.HitLines) != 2 {
					t.Fatalf("clean full unwrap = %#v", exported)
				}
			},
		},
		{
			name: "lazyGrepFnEntry",
			newMinimal: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyGrepFnEntry{vm: vm, item: &grepFnEntry{
					Found: true, File: "g.go", Symbol: "Run",
					StartLine: 1, EndLine: 8, HitLines: nil, Text: "func Run() {}",
				}}
				return v, vm.NewDynamicObject(v)
			},
			newFull: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyGrepFnEntry{vm: vm, item: &grepFnEntry{
					Found: true, File: "g.go", Symbol: "Exec", Receiver: "*Runner",
					Signature: "func (r *Runner) Exec()", StartLine: 10, EndLine: 40,
					HitLines: []int{15}, Truncated: true, Text: "func (r *Runner) Exec() {}",
				}}
				return v, vm.NewDynamicObject(v)
			},
			minimalKeys:   []string{"found", "file", "symbol", "startLine", "endLine", "hitLines", "text"},
			fullKeys:      []string{"found", "file", "symbol", "receiver", "signature", "startLine", "endLine", "hitLines", "truncated", "text"},
			absentInMin:   []string{"receiver", "signature", "truncated"},
			deleteBaseKey: "text",
			deleteOptKey:  "truncated",
			setOptKey:     "signature",
			cleanMinCheck: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(*grepFnEntry)
				if !ok || got == nil || got.Symbol != "Run" || got.Truncated {
					t.Fatalf("clean minimal unwrap = %#v", exported)
				}
			},
			cleanFullChk: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(*grepFnEntry)
				if !ok || got == nil || got.Receiver != "*Runner" || !got.Truncated || len(got.HitLines) != 1 {
					t.Fatalf("clean full unwrap = %#v", exported)
				}
			},
		},
		{
			name: "lazyReadManyResult",
			newMinimal: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyReadManyResult{vm: vm, item: readManyResult{
					Path: "missing.go", Exists: false,
				}}
				return v, vm.NewDynamicObject(v)
			},
			newFull: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyReadManyResult{vm: vm, item: readManyResult{
					Path: "ok.go", Exists: true, Size: 128, Lines: 12,
					StartLine: 1, EndLine: 10, Text: "package main",
					Truncated: true, Error: "partial",
				}}
				return v, vm.NewDynamicObject(v)
			},
			minimalKeys:   []string{"path", "exists"},
			fullKeys:      []string{"path", "exists", "size", "lines", "startLine", "endLine", "text", "truncated", "error"},
			absentInMin:   []string{"size", "lines", "startLine", "endLine", "text", "truncated", "error"},
			deleteBaseKey: "path",
			deleteOptKey:  "error",
			setOptKey:     "error",
			cleanMinCheck: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(readManyResult)
				want := readManyResult{Path: "missing.go", Exists: false}
				if !ok || got != want {
					t.Fatalf("clean minimal unwrap = %#v, want %#v", exported, want)
				}
			},
			cleanFullChk: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(readManyResult)
				if !ok || got.Size != 128 || got.Lines != 12 || !got.Truncated || got.Error != "partial" {
					t.Fatalf("clean full unwrap = %#v", exported)
				}
			},
		},
		{
			name: "lazyZipEntryInfo",
			newMinimal: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyZipEntryInfo{vm: vm, item: zipEntryInfo{
					Name: "dir/", Size: 0, CompressedSize: 0, IsDir: true,
				}}
				return v, vm.NewDynamicObject(v)
			},
			newFull: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyZipEntryInfo{vm: vm, item: zipEntryInfo{
					Name: "a.txt", Size: 100, CompressedSize: 42, IsDir: false,
				}}
				return v, vm.NewDynamicObject(v)
			},
			minimalKeys:   []string{"name", "size", "compressedSize", "isDir"},
			fullKeys:      []string{"name", "size", "compressedSize", "isDir"},
			deleteBaseKey: "compressedSize",
			cleanMinCheck: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(zipEntryInfo)
				want := zipEntryInfo{Name: "dir/", Size: 0, CompressedSize: 0, IsDir: true}
				if !ok || got != want {
					t.Fatalf("clean minimal unwrap = %#v, want %#v", exported, want)
				}
			},
			cleanFullChk: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(zipEntryInfo)
				want := zipEntryInfo{Name: "a.txt", Size: 100, CompressedSize: 42, IsDir: false}
				if !ok || got != want {
					t.Fatalf("clean full unwrap = %#v, want %#v", exported, want)
				}
			},
		},
		{
			name: "lazyReadFnResult",
			newMinimal: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyReadFnResult{vm: vm, item: readFnResult{
					Found: false, File: "r.go", Symbol: "Missing",
				}}
				return v, vm.NewDynamicObject(v)
			},
			newFull: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyReadFnResult{vm: vm, item: readFnResult{
					Found: true, File: "r.go", Symbol: "Do", Receiver: "*T",
					Signature: "func (t *T) Do()", StartLine: 5, EndLine: 20,
					Truncated: true, Text: "func (t *T) Do() {}",
					Matches: []int{5, 30}, Suggestions: []string{"DoIt", "Done"},
				}}
				return v, vm.NewDynamicObject(v)
			},
			minimalKeys:   []string{"found", "file", "symbol"},
			fullKeys:      []string{"found", "file", "symbol", "receiver", "signature", "startLine", "endLine", "truncated", "text", "matches", "suggestions"},
			absentInMin:   []string{"receiver", "signature", "startLine", "endLine", "truncated", "text", "matches", "suggestions"},
			deleteBaseKey: "symbol",
			deleteOptKey:  "suggestions",
			setOptKey:     "receiver",
			cleanMinCheck: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(readFnResult)
				if !ok || got.Found || got.File != "r.go" || got.Symbol != "Missing" {
					t.Fatalf("clean minimal unwrap = %#v", exported)
				}
			},
			cleanFullChk: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(readFnResult)
				if !ok || !got.Found || got.Receiver != "*T" || len(got.Matches) != 2 || len(got.Suggestions) != 2 {
					t.Fatalf("clean full unwrap = %#v", exported)
				}
			},
		},
		{
			name: "lazyZipGrepHit",
			newMinimal: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyZipGrepHit{vm: vm, item: zipGrepHit{
					Entry: "a/b.txt", Line: 7, Text: "needle",
				}}
				return v, vm.NewDynamicObject(v)
			},
			newFull: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyZipGrepHit{vm: vm, item: zipGrepHit{
					Entry: "c/d.txt", Line: 42, Text: "haystack",
				}}
				return v, vm.NewDynamicObject(v)
			},
			minimalKeys:   []string{"entry", "line", "text"},
			fullKeys:      []string{"entry", "line", "text"},
			deleteBaseKey: "text",
			cleanMinCheck: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(zipGrepHit)
				want := zipGrepHit{Entry: "a/b.txt", Line: 7, Text: "needle"}
				if !ok || got != want {
					t.Fatalf("clean minimal unwrap = %#v, want %#v", exported, want)
				}
			},
			cleanFullChk: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(zipGrepHit)
				want := zipGrepHit{Entry: "c/d.txt", Line: 42, Text: "haystack"}
				if !ok || got != want {
					t.Fatalf("clean full unwrap = %#v, want %#v", exported, want)
				}
			},
		},
		{
			name: "lazyJobSummary",
			newMinimal: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyJobSummary{vm: vm, item: JobSummary{
					ID: 1, Cmd: "echo hi", Running: true, Code: 0, ElapsedMs: 12, Bytes: 3,
				}}
				return v, vm.NewDynamicObject(v)
			},
			newFull: func(vm *goja.Runtime) (lazyDynamicView, goja.Value) {
				v := &lazyJobSummary{vm: vm, item: JobSummary{
					ID: 2, Cmd: "go test", Running: false, Code: 0, ElapsedMs: 55, Bytes: 120, Tail: "PASS",
				}}
				return v, vm.NewDynamicObject(v)
			},
			minimalKeys:   []string{"id", "cmd", "running", "code", "elapsedMs", "bytes"},
			fullKeys:      []string{"id", "cmd", "running", "code", "elapsedMs", "bytes", "tail"},
			absentInMin:   []string{"tail"},
			deleteBaseKey: "cmd",
			deleteOptKey:  "tail",
			setOptKey:     "tail",
			cleanMinCheck: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(JobSummary)
				want := JobSummary{ID: 1, Cmd: "echo hi", Running: true, Code: 0, ElapsedMs: 12, Bytes: 3}
				if !ok || got != want {
					t.Fatalf("clean minimal unwrap = %#v, want %#v", exported, want)
				}
			},
			cleanFullChk: func(t *testing.T, exported any) {
				t.Helper()
				got, ok := exported.(JobSummary)
				want := JobSummary{ID: 2, Cmd: "go test", Running: false, Code: 0, ElapsedMs: 55, Bytes: 120, Tail: "PASS"}
				if !ok || got != want {
					t.Fatalf("clean full unwrap = %#v, want %#v", exported, want)
				}
			},
		},
	}
}

func TestLazyGojaViewsContract(t *testing.T) {
	for _, tc := range lazyViewCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("clean_minimal_and_full", func(t *testing.T) {
				vm := goja.New()
				minView, minObj := tc.newMinimal(vm)
				if minView.isDirty() {
					t.Fatalf("expected minimal view to start clean")
				}
				if got := minView.Keys(); !slices.Equal(got, tc.minimalKeys) {
					t.Fatalf("minimal Keys() = %v, want %v", got, tc.minimalKeys)
				}
				for _, k := range tc.minimalKeys {
					if !minView.Has(k) {
						t.Fatalf("minimal Has(%q) = false, want true", k)
					}
					if minView.Get(k) == nil {
						t.Fatalf("minimal Get(%q) = nil, want non-nil", k)
					}
				}
				for _, k := range tc.absentInMin {
					if minView.Has(k) {
						t.Fatalf("minimal Has(%q) = true, want false", k)
					}
					if minView.Get(k) != nil {
						t.Fatalf("minimal Get(%q) = %v, want nil", k, minView.Get(k))
					}
				}
				if minView.Has("__unknown__") || minView.Get("__unknown__") != nil {
					t.Fatalf("expected unknown key to be absent on minimal view")
				}
				tc.cleanMinCheck(t, normalizeExportedResult(minObj.Export(), 0))

				fullView, fullObj := tc.newFull(vm)
				if fullView.isDirty() {
					t.Fatalf("expected full view to start clean")
				}
				if got := fullView.Keys(); !slices.Equal(got, tc.fullKeys) {
					t.Fatalf("full Keys() = %v, want %v", got, tc.fullKeys)
				}
				for _, k := range tc.fullKeys {
					if !fullView.Has(k) {
						t.Fatalf("full Has(%q) = false, want true", k)
					}
					if fullView.Get(k) == nil {
						t.Fatalf("full Get(%q) = nil, want non-nil", k)
					}
				}
				if fullView.Has("__unknown__") || fullView.Get("__unknown__") != nil {
					t.Fatalf("expected unknown key to be absent on full view")
				}
				tc.cleanFullChk(t, normalizeExportedResult(fullObj.Export(), 0))
			})

			t.Run("set_keys_and_dirty_unwrap", func(t *testing.T) {
				vm := goja.New()
				view, obj := tc.newMinimal(vm)

				// Override a base key and ensure it is not duplicated in Keys().
				if !view.Set(tc.deleteBaseKey, vm.ToValue("overridden")) {
					t.Fatalf("Set base key returned false")
				}
				if !view.isDirty() {
					t.Fatalf("expected view to be dirty after Set")
				}
				if got := view.Get(tc.deleteBaseKey); got == nil || got.String() != "overridden" {
					t.Fatalf("Get(%q) after Set = %v, want overridden", tc.deleteBaseKey, got)
				}

				// Optionally set an absent optional key on the minimal fixture.
				wantExtraOrder := []string{}
				if tc.setOptKey != "" {
					if !view.Set(tc.setOptKey, vm.ToValue("opt-val")) {
						t.Fatalf("Set optional key returned false")
					}
					wantExtraOrder = append(wantExtraOrder, tc.setOptKey)
				}

				// Add three extra keys in order and overwrite the middle one (order must stay stable).
				view.Set("extA", vm.ToValue(1))
				view.Set("extB", vm.ToValue("two"))
				view.Set("extC", vm.ToValue(true))
				view.Set("extB", vm.ToValue("two-updated"))
				wantExtraOrder = append(wantExtraOrder, "extA", "extB", "extC")

				wantKeys := append(slices.Clone(tc.minimalKeys), wantExtraOrder...)
				if got := view.Keys(); !slices.Equal(got, wantKeys) {
					t.Fatalf("Keys() after Set = %v, want %v", got, wantKeys)
				}
				for _, k := range wantExtraOrder {
					if !view.Has(k) {
						t.Fatalf("Has(%q) = false after Set", k)
					}
				}

				exported, ok := normalizeExportedResult(obj.Export(), 0).(map[string]any)
				if !ok {
					t.Fatalf("expected dirty unwrap to return map[string]any, got %T", normalizeExportedResult(obj.Export(), 0))
				}
				if exported[tc.deleteBaseKey] != "overridden" {
					t.Fatalf("exported[%q] = %#v, want overridden", tc.deleteBaseKey, exported[tc.deleteBaseKey])
				}
				if exported["extA"] != int64(1) || exported["extB"] != "two-updated" || exported["extC"] != true {
					t.Fatalf("unexpected exported extra keys: %#v", exported)
				}
				if tc.setOptKey != "" && exported[tc.setOptKey] != "opt-val" {
					t.Fatalf("exported[%q] = %#v, want opt-val", tc.setOptKey, exported[tc.setOptKey])
				}
			})

			t.Run("delete_splice_and_readd", func(t *testing.T) {
				vm := goja.New()
				view, obj := tc.newFull(vm)

				// Delete directly when mut is nil (exercises lazy mut allocation in deleteLazyStructProp).
				if !view.Delete(tc.deleteBaseKey) {
					t.Fatalf("Delete(%q) returned false", tc.deleteBaseKey)
				}
				if !view.isDirty() {
					t.Fatalf("expected view dirty after Delete")
				}
				if view.Has(tc.deleteBaseKey) || view.Get(tc.deleteBaseKey) != nil {
					t.Fatalf("deleted base key %q still visible", tc.deleteBaseKey)
				}

				if tc.deleteOptKey != "" {
					if !view.Delete(tc.deleteOptKey) {
						t.Fatalf("Delete(%q) returned false", tc.deleteOptKey)
					}
					if view.Has(tc.deleteOptKey) || view.Get(tc.deleteOptKey) != nil {
						t.Fatalf("deleted optional key %q still visible", tc.deleteOptKey)
					}
				}

				// Add extras and delete middle ("extMid") and trailing ("extTail") entries in extraOrder.
				view.Set("extHead", vm.ToValue("h"))
				view.Set("extMid", vm.ToValue("m"))
				view.Set("extTail", vm.ToValue("t"))
				view.Delete("extMid")
				view.Delete("extTail")
				view.Delete("neverExisted")

				if view.Has("extMid") || view.Get("extMid") != nil {
					t.Fatalf("deleted middle extra key still visible")
				}
				if view.Has("extTail") || view.Get("extTail") != nil {
					t.Fatalf("deleted trailing extra key still visible")
				}

				var wantKeys []string
				for _, k := range tc.fullKeys {
					if k == tc.deleteBaseKey || (tc.deleteOptKey != "" && k == tc.deleteOptKey) {
						continue
					}
					wantKeys = append(wantKeys, k)
				}
				wantKeys = append(wantKeys, "extHead")
				if got := view.Keys(); !slices.Equal(got, wantKeys) {
					t.Fatalf("Keys() after Delete = %v, want %v", got, wantKeys)
				}

				exported, ok := normalizeExportedResult(obj.Export(), 0).(map[string]any)
				if !ok {
					t.Fatalf("expected map[string]any on dirty export")
				}
				if _, exists := exported[tc.deleteBaseKey]; exists {
					t.Fatalf("deleted base key %q present in export: %#v", tc.deleteBaseKey, exported)
				}
				if tc.deleteOptKey != "" {
					if _, exists := exported[tc.deleteOptKey]; exists {
						t.Fatalf("deleted optional key %q present in export: %#v", tc.deleteOptKey, exported)
					}
				}
				if _, exists := exported["extMid"]; exists {
					t.Fatalf("deleted middle extra key present in export")
				}
				if _, exists := exported["extTail"]; exists {
					t.Fatalf("deleted trailing extra key present in export")
				}
				if exported["extHead"] != "h" {
					t.Fatalf("extHead = %#v, want h", exported["extHead"])
				}

				// Re-add previously deleted base key and extra key with Set.
				view.Set(tc.deleteBaseKey, vm.ToValue("restored-base"))
				view.Set("extMid", vm.ToValue("restored-mid"))
				if !view.Has(tc.deleteBaseKey) || view.Get(tc.deleteBaseKey).String() != "restored-base" {
					t.Fatalf("re-added base key %q not restored", tc.deleteBaseKey)
				}
				if !view.Has("extMid") || view.Get("extMid").String() != "restored-mid" {
					t.Fatalf("re-added extra key extMid not restored")
				}

				var wantRestoredKeys []string
				for _, k := range tc.fullKeys {
					if tc.deleteOptKey != "" && k == tc.deleteOptKey {
						continue
					}
					wantRestoredKeys = append(wantRestoredKeys, k)
				}
				wantRestoredKeys = append(wantRestoredKeys, "extHead", "extMid")
				if got := view.Keys(); !slices.Equal(got, wantRestoredKeys) {
					t.Fatalf("Keys() after re-add = %v, want %v", got, wantRestoredKeys)
				}
				exportedAfter := normalizeExportedResult(obj.Export(), 0).(map[string]any)
				if exportedAfter[tc.deleteBaseKey] != "restored-base" || exportedAfter["extMid"] != "restored-mid" {
					t.Fatalf("re-added keys missing from export: %#v", exportedAfter)
				}
			})

			t.Run("goja_js_runtime_dispatch", func(t *testing.T) {
				vm := goja.New()
				_, obj := tc.newFull(vm)
				if err := vm.Set("obj", obj); err != nil {
					t.Fatal(err)
				}
				if err := vm.Set("delKey", tc.deleteBaseKey); err != nil {
					t.Fatal(err)
				}
				res, err := vm.RunString(`
					const hadBefore = (delKey in obj);
					const keysBefore = Object.keys(obj);
					delete obj[delKey];
					const hadAfterDel = (delKey in obj);
					const valAfterDel = obj[delKey];
					obj.note = "ok";
					obj.extra2 = 42;
					delete obj.note;
					obj.note = "readded";
					const keysAfter = Object.keys(obj);
					const jsonStr = JSON.stringify(obj);
					obj[delKey] = "restored";
					const hadRestored = (delKey in obj);
					({ hadBefore, keysBefore, hadAfterDel, valAfterDelIsUndef: valAfterDel === undefined, keysAfter, jsonStr, hadRestored, obj });
				`)
				if err != nil {
					t.Fatalf("JS error: %v", err)
				}
				m, ok := normalizeExportedResult(res.Export(), 0).(map[string]any)
				if !ok {
					t.Fatalf("expected map result, got %T", res.Export())
				}
				if m["hadBefore"] != true || m["hadAfterDel"] != false || m["valAfterDelIsUndef"] != true || m["hadRestored"] != true {
					t.Fatalf("unexpected JS operator checks: %#v", m)
				}
				// Verify JSON.stringify omitted the deleted key and included extra2 and re-added note in order.
				var parsed map[string]any
				if err := json.Unmarshal([]byte(m["jsonStr"].(string)), &parsed); err != nil {
					t.Fatalf("JSON.stringify output invalid: %v (%v)", err, m["jsonStr"])
				}
				if _, exists := parsed[tc.deleteBaseKey]; exists {
					t.Fatalf("JSON.stringify included deleted key %q: %s", tc.deleteBaseKey, m["jsonStr"])
				}
				if parsed["extra2"] != float64(42) || parsed["note"] != "readded" {
					t.Fatalf("JSON.stringify missing added keys: %s", m["jsonStr"])
				}
				// Verify returned obj normalized cleanly with restored base key.
				exportedObj, ok := m["obj"].(map[string]any)
				if !ok {
					t.Fatalf("expected normalized obj map, got %T", m["obj"])
				}
				if exportedObj[tc.deleteBaseKey] != "restored" || exportedObj["note"] != "readded" || exportedObj["extra2"] != int64(42) {
					t.Fatalf("unexpected normalized obj: %#v", exportedObj)
				}
			})
		})
	}
}

func TestLazyEditResultContract(t *testing.T) {
	cases := []struct {
		name        string
		makeResult  func(vm *goja.Runtime) *lazyEditResult
		wantKeys    []string
		absentKeys  []string
		deleteKey   string
		expectDiff  bool
		expectLines bool
		expectMulti bool
	}{
		{
			name: "single_edit_no_diff",
			makeResult: func(vm *goja.Runtime) *lazyEditResult {
				return &lazyEditResult{
					vm:          vm,
					rel:         "a.go",
					occurrences: 1,
					dryRun:      false,
					hasDiff:     false,
				}
			},
			wantKeys:   []string{"ok", "changed", "occurrences", "file", "dryRun"},
			absentKeys: []string{"editsApplied", "startLine", "endLine", "diff"},
			deleteKey:  "occurrences",
		},
		{
			name: "single_edit_with_computed_diff",
			makeResult: func(vm *goja.Runtime) *lazyEditResult {
				return &lazyEditResult{
					vm:          vm,
					sb:          &sandbox{diffMode: "unified"},
					abs:         "/tmp/a.go",
					rel:         "a.go",
					oldBytes:    []byte("alpha\n"),
					newBytes:    []byte("beta\n"),
					occurrences: 1,
					dryRun:      true,
					hasDiff:     true,
				}
			},
			wantKeys:   []string{"ok", "changed", "occurrences", "file", "dryRun", "diff"},
			absentKeys: []string{"editsApplied", "startLine", "endLine"},
			deleteKey:  "diff",
			expectDiff: true,
		},
		{
			name: "multi_edit_with_cached_diff",
			makeResult: func(vm *goja.Runtime) *lazyEditResult {
				return &lazyEditResult{
					vm:           vm,
					rel:          "b.go",
					occurrences:  3,
					editsApplied: 2,
					isMulti:      true,
					hasDiff:      true,
					diffComputed: true,
					cachedDiff:   "@@ -1 +1 @@\n-a\n+b\n",
				}
			},
			wantKeys:    []string{"ok", "changed", "occurrences", "file", "dryRun", "editsApplied", "diff"},
			absentKeys:  []string{"startLine", "endLine"},
			deleteKey:   "editsApplied",
			expectDiff:  true,
			expectMulti: true,
		},
		{
			name: "edit_lines_with_cached_diff",
			makeResult: func(vm *goja.Runtime) *lazyEditResult {
				return &lazyEditResult{
					vm:           vm,
					rel:          "c.go",
					startLine:    5,
					endLine:      10,
					isLines:      true,
					hasDiff:      true,
					diffComputed: true,
					cachedDiff:   "@@ -5 +5 @@\n-old\n+new\n",
				}
			},
			wantKeys:    []string{"ok", "changed", "file", "startLine", "endLine", "dryRun", "diff"},
			absentKeys:  []string{"occurrences", "editsApplied"},
			deleteKey:   "startLine",
			expectDiff:  true,
			expectLines: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vm := goja.New()
			lr := tc.makeResult(vm)
			obj := vm.NewDynamicObject(lr)

			// Clean state checks.
			if got := lr.Keys(); !slices.Equal(got, tc.wantKeys) {
				t.Fatalf("clean Keys() = %v, want %v", got, tc.wantKeys)
			}
			for _, k := range tc.wantKeys {
				if !lr.Has(k) {
					t.Fatalf("Has(%q) = false, want true", k)
				}
				if lr.Get(k) == nil {
					t.Fatalf("Get(%q) = nil, want non-nil", k)
				}
			}
			for _, k := range tc.absentKeys {
				if lr.Has(k) {
					t.Fatalf("Has(%q) = true, want false", k)
				}
				if lr.Get(k) != nil {
					t.Fatalf("Get(%q) = %v, want nil", k, lr.Get(k))
				}
			}
			cleanMap, err := lr.toMap()
			if err != nil {
				t.Fatalf("toMap error: %v", err)
			}
			if cleanMap["ok"] != true || cleanMap["changed"] != true || cleanMap["file"] != lr.rel {
				t.Fatalf("unexpected clean toMap: %#v", cleanMap)
			}
			if tc.expectDiff && (cleanMap["diff"] == nil || cleanMap["diff"] == "") {
				t.Fatalf("expected non-empty diff in toMap, got %#v", cleanMap["diff"])
			}

			// Mutate via Set (override standard key + add multiple extra keys including nil/null/undefined).
			lr.Set("file", vm.ToValue("renamed.go"))
			lr.Set("note", vm.ToValue("annotated"))
			lr.Set("nullVal", goja.Null())
			lr.Set("undefVal", goja.Undefined())
			if !lr.Has("note") || lr.Get("note").String() != "annotated" {
				t.Fatalf("extra key note not readable")
			}

			// Delete standard key, mode-specific key, extra key, and unknown key.
			lr.Delete("changed")
			lr.Delete(tc.deleteKey)
			lr.Delete("note")
			lr.Delete("unknown")

			if lr.Has("changed") || lr.Get("changed") != nil {
				t.Fatalf("deleted key changed still visible")
			}
			if lr.Has(tc.deleteKey) || lr.Get(tc.deleteKey) != nil {
				t.Fatalf("deleted key %q still visible", tc.deleteKey)
			}
			if lr.Has("note") || lr.Get("note") != nil {
				t.Fatalf("deleted extra key note still visible")
			}

			// Keys() on lazyEditResult iterates r.extra map directly, so compare as sorted sets.
			gotKeys := slices.Clone(lr.Keys())
			slices.Sort(gotKeys)
			var wantKeys []string
			for _, k := range tc.wantKeys {
				if k == "changed" || k == tc.deleteKey {
					continue
				}
				wantKeys = append(wantKeys, k)
			}
			wantKeys = append(wantKeys, "nullVal", "undefVal")
			slices.Sort(wantKeys)
			if !slices.Equal(gotKeys, wantKeys) {
				t.Fatalf("sorted Keys() after Delete = %v, want %v", gotKeys, wantKeys)
			}

			exported, ok := normalizeExportedResult(obj.Export(), 0).(map[string]any)
			if !ok {
				t.Fatalf("expected map[string]any from normalizeExportedResult")
			}
			if _, exists := exported["changed"]; exists {
				t.Fatalf("deleted key changed present in export")
			}
			if _, exists := exported[tc.deleteKey]; exists {
				t.Fatalf("deleted key %q present in export", tc.deleteKey)
			}
			if _, exists := exported["note"]; exists {
				t.Fatalf("deleted extra key note present in export")
			}
			if exported["file"] != "renamed.go" {
				t.Fatalf("exported[file] = %#v, want renamed.go", exported["file"])
			}
			if v, exists := exported["nullVal"]; !exists || v != nil {
				t.Fatalf("expected nullVal=nil in export, got exists=%v val=%#v", exists, v)
			}
			if v, exists := exported["undefVal"]; !exists || v != nil {
				t.Fatalf("expected undefVal=nil in export, got exists=%v val=%#v", exists, v)
			}

			// Re-add deleted key with Set and verify restoration.
			lr.Set(tc.deleteKey, vm.ToValue("restored"))
			if !lr.Has(tc.deleteKey) || lr.Get(tc.deleteKey).String() != "restored" {
				t.Fatalf("re-added key %q not restored", tc.deleteKey)
			}
			exportedAfter := normalizeExportedResult(obj.Export(), 0).(map[string]any)
			if exportedAfter[tc.deleteKey] != "restored" {
				t.Fatalf("re-added key %q missing from export: %#v", tc.deleteKey, exportedAfter)
			}
		})
	}

	t.Run("empty_diff_returns_undefined_and_js_dispatch", func(t *testing.T) {
		vm := goja.New()
		lr := &lazyEditResult{
			vm:           vm,
			rel:          "empty.go",
			occurrences:  1,
			hasDiff:      true,
			diffComputed: true,
			cachedDiff:   "",
		}
		if got := lr.Get("diff"); !goja.IsUndefined(got) {
			t.Fatalf("expected undefined for empty diff, got %v", got)
		}
		obj := vm.NewDynamicObject(lr)
		if err := vm.Set("res", obj); err != nil {
			t.Fatal(err)
		}
		val, err := vm.RunString(`
			const hadOcc = ("occurrences" in res);
			delete res.occurrences;
			const hadAfter = ("occurrences" in res);
			res.tag = "done";
			const keys = Object.keys(res);
			const jsonStr = JSON.stringify(res);
			({ hadOcc, hadAfter, keys, jsonStr, res });
		`)
		if err != nil {
			t.Fatalf("JS error: %v", err)
		}
		m := normalizeExportedResult(val.Export(), 0).(map[string]any)
		if m["hadOcc"] != true || m["hadAfter"] != false {
			t.Fatalf("unexpected JS delete checks: %#v", m)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(m["jsonStr"].(string)), &parsed); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		if _, exists := parsed["occurrences"]; exists {
			t.Fatalf("deleted occurrences present in JSON: %s", m["jsonStr"])
		}
		if parsed["tag"] != "done" {
			t.Fatalf("added tag missing in JSON: %s", m["jsonStr"])
		}
		resMap := m["res"].(map[string]any)
		if _, exists := resMap["occurrences"]; exists {
			t.Fatalf("deleted occurrences present in normalized export: %#v", resMap)
		}
		if resMap["tag"] != "done" {
			t.Fatalf("added tag missing in normalized export: %#v", resMap)
		}
	})
}

func TestLazyViewsNestedArrayMutations(t *testing.T) {
	t.Run("lazyGrepManyResult_hits_mutated_while_parent_mut_nil", func(t *testing.T) {
		vm := goja.New()
		view := &lazyGrepManyResult{
			vm: vm,
			item: grepManyResult{
				Pattern:           "todo",
				Name:              "todos",
				Count:             1,
				Truncated:         true,
				SkippedLargeFiles: 1,
				Hits:              []grepManyHit{{File: "a.go", Line: 1, Text: "todo"}},
			},
		}
		obj := vm.NewDynamicObject(view)
		if err := vm.Set("res", obj); err != nil {
			t.Fatal(err)
		}
		if _, err := vm.RunString(`res.hits.push({ file: "b.go", line: 2, text: "todo2" });`); err != nil {
			t.Fatalf("JS error: %v", err)
		}
		if view.mut != nil {
			t.Fatalf("expected parent mut to remain nil")
		}
		if !view.isDirty() {
			t.Fatalf("expected parent isDirty() == true after nested hits mutation")
		}
		exported, ok := normalizeExportedResult(obj.Export(), 0).(map[string]any)
		if !ok {
			t.Fatalf("expected map[string]any export")
		}
		hits, ok := exported["hits"].([]any)
		if !ok || len(hits) != 2 {
			t.Fatalf("expected 2 exported hits, got %#v", exported["hits"])
		}
		if exported["name"] != "todos" || exported["truncated"] != true || exported["skippedLargeFiles"] != 1 {
			t.Fatalf("optional fields lost during nested-dirty unwrap: %#v", exported)
		}
	})

	t.Run("lazyCallerEntry_hitLines_and_snippets_mutated_while_parent_mut_nil", func(t *testing.T) {
		vm := goja.New()
		view := &lazyCallerEntry{
			vm: vm,
			item: callerEntry{
				File: "c.go", Caller: "Foo", Receiver: "*S",
				StartLine: 1, EndLine: 20,
				HitLines: []int{5}, Snippets: []string{"call()"},
				Text: "func (s *S) Foo() {}",
			},
		}
		obj := vm.NewDynamicObject(view)
		if err := vm.Set("res", obj); err != nil {
			t.Fatal(err)
		}
		if _, err := vm.RunString(`res.hitLines.push(9); res.snippets.push("call2()");`); err != nil {
			t.Fatalf("JS error: %v", err)
		}
		if view.mut != nil {
			t.Fatalf("expected parent mut to remain nil")
		}
		if !view.isDirty() {
			t.Fatalf("expected parent isDirty() == true")
		}
		exported, ok := normalizeExportedResult(obj.Export(), 0).(map[string]any)
		if !ok {
			t.Fatalf("expected map[string]any export")
		}
		hitLines, ok := exported["hitLines"].([]any)
		if !ok || !reflect.DeepEqual(hitLines, []any{int64(5), int64(9)}) {
			t.Fatalf("unexpected hitLines export: %#v", exported["hitLines"])
		}
		snippets, ok := exported["snippets"].([]any)
		if !ok || !reflect.DeepEqual(snippets, []any{"call()", "call2()"}) {
			t.Fatalf("unexpected snippets export: %#v", exported["snippets"])
		}
	})

	t.Run("lazyGrepFnEntry_hitLines_mutated_while_parent_mut_nil", func(t *testing.T) {
		vm := goja.New()
		view := &lazyGrepFnEntry{
			vm: vm,
			item: &grepFnEntry{
				Found: true, File: "g.go", Symbol: "Work", Receiver: "*W",
				Signature: "func (w *W) Work()", StartLine: 1, EndLine: 10,
				HitLines: []int{3}, Truncated: true, Text: "func (w *W) Work() {}",
			},
		}
		obj := vm.NewDynamicObject(view)
		if err := vm.Set("res", obj); err != nil {
			t.Fatal(err)
		}
		if _, err := vm.RunString(`res.hitLines[0] = 7; res.hitLines.push(8);`); err != nil {
			t.Fatalf("JS error: %v", err)
		}
		if view.mut != nil {
			t.Fatalf("expected parent mut to remain nil")
		}
		if !view.isDirty() {
			t.Fatalf("expected parent isDirty() == true")
		}
		exported, ok := normalizeExportedResult(obj.Export(), 0).(map[string]any)
		if !ok {
			t.Fatalf("expected map[string]any export")
		}
		hitLines, ok := exported["hitLines"].([]any)
		if !ok || !reflect.DeepEqual(hitLines, []any{int64(7), int64(8)}) {
			t.Fatalf("unexpected hitLines export: %#v", exported["hitLines"])
		}
	})

	t.Run("lazyReadFnResult_matches_and_suggestions_mutated_while_parent_mut_nil", func(t *testing.T) {
		vm := goja.New()
		view := &lazyReadFnResult{
			vm: vm,
			item: readFnResult{
				Found: true, File: "r.go", Symbol: "Do", Receiver: "*T",
				Signature: "func (t *T) Do()", StartLine: 1, EndLine: 10,
				Truncated: true, Text: "func (t *T) Do() {}",
				Matches: []int{2}, Suggestions: []string{"DoA"},
			},
		}
		obj := vm.NewDynamicObject(view)
		if err := vm.Set("res", obj); err != nil {
			t.Fatal(err)
		}
		if _, err := vm.RunString(`res.matches.push(4); res.suggestions.push("DoB");`); err != nil {
			t.Fatalf("JS error: %v", err)
		}
		if view.mut != nil {
			t.Fatalf("expected parent mut to remain nil")
		}
		if !view.isDirty() {
			t.Fatalf("expected parent isDirty() == true")
		}
		exported, ok := normalizeExportedResult(obj.Export(), 0).(map[string]any)
		if !ok {
			t.Fatalf("expected map[string]any export")
		}
		matches, ok := exported["matches"].([]any)
		if !ok || !reflect.DeepEqual(matches, []any{int64(2), int64(4)}) {
			t.Fatalf("unexpected matches export: %#v", exported["matches"])
		}
		suggestions, ok := exported["suggestions"].([]any)
		if !ok || !reflect.DeepEqual(suggestions, []any{"DoA", "DoB"}) {
			t.Fatalf("unexpected suggestions export: %#v", exported["suggestions"])
		}
	})
}

func TestLazyViewsExportAndHelperEdgeCases(t *testing.T) {
	t.Run("constructors_and_nil_pointer_views", func(t *testing.T) {
		vm := goja.New()
		if !goja.IsNull(jsCallerEntryVal(vm, nil)) {
			t.Fatalf("expected goja.Null() for nil callerEntry")
		}
		if !goja.IsNull(jsGrepFnEntryVal(vm, nil)) {
			t.Fatalf("expected goja.Null() for nil grepFnEntry")
		}
		if jsStringVal(vm, "hi").String() != "hi" {
			t.Fatalf("unexpected jsStringVal")
		}
		if jsIntVal(vm, 7).ToInteger() != 7 {
			t.Fatalf("unexpected jsIntVal")
		}

		// Exercise all js*Val constructors with non-nil values.
		vals := []goja.Value{
			jsGrepHitVal(vm, grepHit{File: "a.go", Line: 1, Text: "x"}),
			jsGrepManyHitVal(vm, grepManyHit{File: "a.go", Line: 1, Text: "x"}),
			jsGrepManyResultVal(vm, grepManyResult{Pattern: "p"}),
			jsSymHitVal(vm, symHit{File: "a.go", Name: "N", Kind: "func", Line: 1, EndLine: 2}),
			jsCallerEntryVal(vm, &callerEntry{File: "a.go", Caller: "C"}),
			jsGrepFnEntryVal(vm, &grepFnEntry{Found: true, File: "a.go", Symbol: "S"}),
			jsReadManyResultVal(vm, readManyResult{Path: "a.go", Exists: true}),
			jsZipEntryInfoVal(vm, zipEntryInfo{Name: "a.txt"}),
			jsReadFnResultVal(vm, readFnResult{Found: true, File: "a.go", Symbol: "S"}),
			jsZipGrepHitVal(vm, zipGrepHit{Entry: "a.txt", Line: 1, Text: "x"}),
		}
		for i, v := range vals {
			if v == nil || goja.IsNull(v) || goja.IsUndefined(v) {
				t.Fatalf("constructor %d returned nullish value", i)
			}
		}
	})

	t.Run("exportLazySlice_empty_and_nonempty", func(t *testing.T) {
		var nilSlice []int
		emptyOut := exportLazySlice(nilSlice)
		if emptyOut == nil || len(emptyOut) != 0 {
			t.Fatalf("expected non-nil empty slice, got %#v", emptyOut)
		}
		b, err := json.Marshal(emptyOut)
		if err != nil || string(b) != "[]" {
			t.Fatalf("expected JSON [], got %q (err=%v)", string(b), err)
		}
		nonEmpty := []int{1, 2}
		if got := exportLazySlice(nonEmpty); !slices.Equal(got, nonEmpty) {
			t.Fatalf("expected %v, got %v", nonEmpty, got)
		}
	})

	t.Run("mergeExtraExported_null_undefined_nested_and_cycle", func(t *testing.T) {
		vm := goja.New()
		hit := &lazyGrepHit{vm: vm, item: grepHit{File: "a.go", Line: 1, Text: "t"}}
		hitObj := vm.NewDynamicObject(hit)
		nested := jsSymHitVal(vm, symHit{File: "b.go", Name: "Sym", Kind: "func", Line: 2, EndLine: 4})

		hit.Set("nilVal", nil)
		hit.Set("nullVal", goja.Null())
		hit.Set("undefVal", goja.Undefined())
		hit.Set("nestedView", nested)
		hit.Set("self", hitObj)

		// Also set a nested plain JS object via runtime.
		if err := vm.Set("hit", hitObj); err != nil {
			t.Fatal(err)
		}
		if _, err := vm.RunString(`hit.nestedObj = { k: "v", arr: [1, 2] };`); err != nil {
			t.Fatalf("JS error: %v", err)
		}

		exported, ok := normalizeExportedResult(hitObj.Export(), 0).(map[string]any)
		if !ok {
			t.Fatalf("expected map[string]any")
		}
		for _, k := range []string{"nilVal", "nullVal", "undefVal"} {
			if v, exists := exported[k]; !exists || v != nil {
				t.Fatalf("expected %s=nil, got exists=%v val=%#v", k, exists, v)
			}
		}
		if exported["self"] != "[Circular]" {
			t.Fatalf("expected self=[Circular], got %#v", exported["self"])
		}
		sym, ok := exported["nestedView"].(symHit)
		if !ok || sym.Name != "Sym" {
			t.Fatalf("expected unwrapped nestedView symHit, got %#v", exported["nestedView"])
		}
		nestedMap, ok := exported["nestedObj"].(map[string]any)
		if !ok || nestedMap["k"] != "v" {
			t.Fatalf("unexpected nestedObj: %#v", exported["nestedObj"])
		}
	})

	t.Run("lazyEditResult_self_cycle_and_nil_pointer", func(t *testing.T) {
		vm := goja.New()
		lr := &lazyEditResult{vm: vm, rel: "cycle.go", occurrences: 1}
		obj := vm.NewDynamicObject(lr)
		lr.Set("self", obj)
		exported, ok := normalizeExportedResult(obj.Export(), 0).(map[string]any)
		if !ok || exported["self"] != "[Circular]" {
			t.Fatalf("expected lazyEditResult self=[Circular], got %#v", exported)
		}
		var nilLR *lazyEditResult
		if got := normalizeExportedResult(nilLR, 0); got != nil {
			t.Fatalf("expected nil for typed-nil *lazyEditResult, got %#v", got)
		}
	})

	t.Run("deleteLazyStructProp_splices_first_middle_last", func(t *testing.T) {
		vm := goja.New()
		var mut *lazyStructMut
		// Deleting on nil mut allocates mut and marks deleted.
		deleteLazyStructProp(&mut, "init")
		if !mut.isDeleted("init") {
			t.Fatalf("expected init to be deleted")
		}
		setLazyStructProp(&mut, "a", vm.ToValue(1))
		setLazyStructProp(&mut, "b", vm.ToValue(2))
		setLazyStructProp(&mut, "c", vm.ToValue(3))
		setLazyStructProp(&mut, "d", vm.ToValue(4))

		// Splice middle ("b"), trailing ("d"), and leading ("a").
		deleteLazyStructProp(&mut, "b")
		if !slices.Equal(mut.extraOrder, []string{"a", "c", "d"}) {
			t.Fatalf("after deleting middle: %v", mut.extraOrder)
		}
		deleteLazyStructProp(&mut, "d")
		if !slices.Equal(mut.extraOrder, []string{"a", "c"}) {
			t.Fatalf("after deleting trailing: %v", mut.extraOrder)
		}
		deleteLazyStructProp(&mut, "a")
		if !slices.Equal(mut.extraOrder, []string{"c"}) {
			t.Fatalf("after deleting leading: %v", mut.extraOrder)
		}
	})
}

func TestLazyViewsPrimitivePoolInternerAndSlab(t *testing.T) {
	t.Run("primitive_pool_cross_runtime_and_boundaries", func(t *testing.T) {
		vm1 := goja.New()
		vm2 := goja.New()

		if jsBoolVal(true) != jsBoolTrue || !jsBoolVal(true).ToBoolean() {
			t.Fatalf("unexpected jsBoolVal(true)")
		}
		if jsBoolVal(false) != jsBoolFalse || jsBoolVal(false).ToBoolean() {
			t.Fatalf("unexpected jsBoolVal(false)")
		}
		if jsStringVal(vm1, "") != jsEmptyString || jsStringVal(vm2, "") != jsEmptyString {
			t.Fatalf("expected pooled empty string across runtimes")
		}

		for _, n := range []int{0, 1, 255, 256, 4095} {
			v1 := jsIntVal(vm1, n)
			v2 := jsIntVal(vm2, n)
			if v1 != v2 || v1 != jsSmallInts[n] {
				t.Fatalf("expected pooled int %d across runtimes", n)
			}
			if jsInt64Val(vm1, int64(n)) != jsSmallInts[n] {
				t.Fatalf("expected pooled int64 %d", n)
			}
			if jsUint64Val(vm1, uint64(n)) != jsSmallInts[n] {
				t.Fatalf("expected pooled uint64 %d", n)
			}
		}

		// Out-of-pool values fall back to runtime ToValue cleanly.
		if got := jsIntVal(vm1, -1).ToInteger(); got != -1 {
			t.Fatalf("expected -1, got %d", got)
		}
		if got := jsIntVal(vm1, jsSmallIntPoolSize).ToInteger(); got != jsSmallIntPoolSize {
			t.Fatalf("expected %d, got %d", jsSmallIntPoolSize, got)
		}
		if got := jsInt64Val(vm1, -42).ToInteger(); got != -42 {
			t.Fatalf("expected -42, got %d", got)
		}
		if got := jsInt64Val(vm1, 1<<40).ToInteger(); got != 1<<40 {
			t.Fatalf("expected %d, got %d", int64(1<<40), got)
		}
		bigU64 := uint64(1) << 63
		if got := jsUint64Val(vm1, bigU64).ToFloat(); got != float64(bigU64) {
			t.Fatalf("expected %v, got %v", float64(bigU64), got)
		}

		// Verify pooled values work inside JS expressions on independent runtimes.
		for _, vm := range []*goja.Runtime{vm1, vm2} {
			_ = vm.Set("bTrue", jsBoolVal(true))
			_ = vm.Set("bFalse", jsBoolVal(false))
			_ = vm.Set("emptyStr", jsStringVal(vm, ""))
			_ = vm.Set("n300", jsIntVal(vm, 300))
			_ = vm.Set("n4095", jsIntVal(vm, 4095))
			v, err := vm.RunString(`bTrue === true && bFalse === false && emptyStr === "" && n300 === 300 && n4095 === 4095 && (n300 + n4095) === 4395`)
			if err != nil || !v.ToBoolean() {
				t.Fatalf("cross-runtime JS check failed: v=%v err=%v", v, err)
			}
		}
	})

	t.Run("string_interner_dedup_cap_and_nil_fallback", func(t *testing.T) {
		vm := goja.New()

		// Nil interner fallback allocates no map and handles empty & non-empty strings.
		var nilIntern *jsStringInterner
		if jsInternStringVal(vm, nilIntern, "") != jsEmptyString {
			t.Fatalf("expected empty string pool on nil interner")
		}
		if got := jsInternStringVal(vm, nilIntern, "standalone.go").String(); got != "standalone.go" {
			t.Fatalf("unexpected nil interner fallback: %q", got)
		}

		// Consecutive identical strings use fast-path lastKey without allocating map.
		var single jsStringInterner
		v1 := single.intern(vm, "same.go")
		v2 := single.intern(vm, "same.go")
		if v1 != v2 {
			t.Fatalf("expected identical goja.Value for repeated string")
		}
		if single.vals != nil {
			t.Fatalf("expected nil map for single distinct string")
		}

		// Unique-only scan stays bounded by probe limit.
		var uniqueOnly jsStringInterner
		for i := range 200 {
			got := uniqueOnly.intern(vm, fmt.Sprintf("unique_%03d.go", i))
			if got.String() != fmt.Sprintf("unique_%03d.go", i) {
				t.Fatalf("unexpected value at %d: %q", i, got.String())
			}
		}
		if len(uniqueOnly.vals) > jsStringInternProbeLimit {
			t.Fatalf("expected unique-only interner <= %d entries, got %d", jsStringInternProbeLimit, len(uniqueOnly.vals))
		}

		// Repeating strings unlock full map up to maxJSStringInternEntries (512).
		var bounded jsStringInterner
		a1 := bounded.intern(vm, "repeat.go")
		a2 := bounded.intern(vm, "repeat.go")
		if a1 != a2 {
			t.Fatalf("expected repeated string hit")
		}
		for i := range maxJSStringInternEntries + 100 {
			s := fmt.Sprintf("file_%04d.go", i)
			v := bounded.intern(vm, s)
			if v.String() != s {
				t.Fatalf("unexpected string %q", v.String())
			}
		}
		if len(bounded.vals) != maxJSStringInternEntries {
			t.Fatalf("expected bounded interner capped at %d, got %d", maxJSStringInternEntries, len(bounded.vals))
		}
	})

	t.Run("slab_lazy_chunks_identity_unique_ptrs_and_cow", func(t *testing.T) {
		vm := goja.New()
		items := make([]grepManyHit, 1000)
		for i := range items {
			items[i] = grepManyHit{
				File: fmt.Sprintf("pkg/file_%02d.go", i%10),
				Line: i + 1,
				Text: fmt.Sprintf("line %d", i+1),
			}
		}

		arrObj, da := newTypedDynamicObjectArrayWithBackend(vm, items, newGrepManyHitSlab)
		if da.slab != nil || da.cached != nil {
			t.Fatalf("expected O(1) lazy creation with nil slab and nil cached")
		}
		if da.Len() != 1000 {
			t.Fatalf("expected len 1000, got %d", da.Len())
		}
		if da.slab != nil {
			t.Fatalf("Len() should not allocate slab")
		}

		// Partial access of first 5 elements allocates only chunk 0.
		for i := range 5 {
			v := da.Get(i)
			if v == nil || v != da.Get(i) {
				t.Fatalf("expected stable cached identity at %d", i)
			}
		}
		slab, ok := da.slab.(*lazyViewSlab[grepManyHit, lazyGrepManyHit, *lazyGrepManyHit])
		if !ok {
			t.Fatalf("unexpected slab type %T", da.slab)
		}
		if len(slab.chunks) != (1000+lazyViewChunkSize-1)/lazyViewChunkSize {
			t.Fatalf("unexpected chunk table len: %d", len(slab.chunks))
		}
		if slab.chunks[0] == nil {
			t.Fatalf("expected chunk 0 to be allocated")
		}
		for c := 1; c < len(slab.chunks); c++ {
			if slab.chunks[c] != nil {
				t.Fatalf("expected chunk %d to remain nil on partial access", c)
			}
		}

		// Access across multiple chunks (0..149) and verify unique exportVisitPtr per element.
		ptrs := make(map[uintptr]int, 150)
		for i := range 150 {
			v := da.Get(i)
			u, ok := v.Export().(dynamicObjectUnwrapper)
			if !ok {
				t.Fatalf("expected dynamicObjectUnwrapper at %d", i)
			}
			ptr := u.exportVisitPtr()
			if prev, dup := ptrs[ptr]; dup {
				t.Fatalf("duplicate exportVisitPtr %#x for elements %d and %d", ptr, prev, i)
			}
			ptrs[ptr] = i
		}
		if slab.chunks[2] == nil || slab.chunks[3] != nil {
			t.Fatalf("expected chunks 0..2 allocated and chunk 3 nil")
		}

		// Verify JS identity, field values, and clean unwrap.
		_ = vm.Set("arr", arrObj)
		res, err := vm.RunString(`arr[0] === arr[0] && arr[64] === arr[64] && arr[64].line === 65 && arr[64].file === "pkg/file_04.go"`)
		if err != nil || !res.ToBoolean() {
			t.Fatalf("JS slab verification failed: res=%v err=%v", res, err)
		}
		if da.isDirty() {
			t.Fatalf("expected unmutated slab array to remain clean")
		}

		// Verify COW Set materializes, clears slab, and does not mutate backing Go slice.
		if !da.Set(0, vm.ToValue("replaced")) {
			t.Fatalf("Set(0) failed")
		}
		if !da.isMutated || da.slab != nil {
			t.Fatalf("expected materialize to set isMutated and clear slab")
		}
		if items[0].File != "pkg/file_00.go" || items[0].Line != 1 {
			t.Fatalf("backing Go slice mutated: %+v", items[0])
		}
	})

	t.Run("slab_pointer_slice_nil_elements", func(t *testing.T) {
		vm := goja.New()
		callers := []*callerEntry{nil, {File: "a.go", Caller: "Fn", StartLine: 1, EndLine: 5}}
		arr := buildTypedJSArray(vm, callers)
		_ = vm.Set("callers", arr)
		v, err := vm.RunString(`callers[0] === null && callers[1].file === "a.go" && callers[1].caller === "Fn"`)
		if err != nil || !v.ToBoolean() {
			t.Fatalf("nil pointer element in slab array failed: v=%v err=%v", v, err)
		}

		fnEntries := []*grepFnEntry{nil, {Found: true, File: "b.go", Symbol: "Sym", StartLine: 2, EndLine: 8, Text: "body"}}
		arr2 := buildTypedJSArray(vm, fnEntries)
		_ = vm.Set("fnEntries", arr2)
		v2, err := vm.RunString(`fnEntries[0] === null && fnEntries[1].found === true && fnEntries[1].symbol === "Sym"`)
		if err != nil || !v2.ToBoolean() {
			t.Fatalf("nil grepFnEntry element in slab array failed: v=%v err=%v", v2, err)
		}
	})
}
