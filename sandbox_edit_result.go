package main

import (
	"reflect"
	"unsafe"

	"github.com/dop251/goja"
)

// lazyEditResult backs the JS object returned by fs.edit and fs.editLines so that
// scripts ignoring res.diff pay zero diff-formatting cost while reading res.diff
// computes and memoizes the exact diff on demand.
type lazyEditResult struct {
	vm           *goja.Runtime
	sb           *sandbox
	abs          string
	rel          string
	oldBytes     []byte
	newBytes     []byte
	occurrences  int
	editsApplied int
	startLine    int
	endLine      int
	isMulti      bool
	isLines      bool
	dryRun       bool
	hasDiff      bool
	diffComputed bool
	cachedDiff   string
	extra        map[string]goja.Value
	deleted      map[string]bool
}

func (r *lazyEditResult) diffString() string {
	if !r.diffComputed {
		r.cachedDiff = r.sb.formatDiffForEditBytes(r.abs, r.rel, r.oldBytes, r.newBytes)
		r.diffComputed = true
	}
	return r.cachedDiff
}

type exportVisitKind uint8

const (
	exportVisitMap exportVisitKind = iota + 1
	exportVisitSlice
	exportVisitLazyEdit
	exportVisitDynamicArray
	exportVisitDynamicObject
)

type exportVisitKey struct {
	kind   exportVisitKind
	ptr    uintptr
	length int
}

const maxNormalizeDepth = 16

func (r *lazyEditResult) toMap() (map[string]any, error) {
	var out map[string]any
	if err := tryGoja(r.vm, func() {
		seen := map[exportVisitKey]struct{}{
			{kind: exportVisitLazyEdit, ptr: uintptr(unsafe.Pointer(r))}: {},
		}
		out = r.toMapNormalized(0, seen)
	}); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *lazyEditResult) toMapNormalized(depth int, seen map[exportVisitKey]struct{}) map[string]any {
	out := make(map[string]any, 8+len(r.extra))
	if r.deleted == nil || !r.deleted["ok"] {
		out["ok"] = true
	}
	if r.deleted == nil || !r.deleted["changed"] {
		out["changed"] = true
	}
	if r.deleted == nil || !r.deleted["file"] {
		out["file"] = r.rel
	}
	if r.deleted == nil || !r.deleted["dryRun"] {
		out["dryRun"] = r.dryRun
	}
	if r.isLines {
		if r.deleted == nil || !r.deleted["startLine"] {
			out["startLine"] = int64(r.startLine)
		}
		if r.deleted == nil || !r.deleted["endLine"] {
			out["endLine"] = int64(r.endLine)
		}
	} else {
		if r.deleted == nil || !r.deleted["occurrences"] {
			out["occurrences"] = int64(r.occurrences)
		}
		if r.isMulti && (r.deleted == nil || !r.deleted["editsApplied"]) {
			out["editsApplied"] = int64(r.editsApplied)
		}
	}
	if r.hasDiff && (r.deleted == nil || !r.deleted["diff"]) {
		if d := r.diffString(); d != "" {
			out["diff"] = d
		}
	}
	for k, v := range r.extra {
		if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
			out[k] = nil
		} else {
			out[k] = normalizeExportedResultSeen(v.Export(), depth+1, seen)
		}
	}
	return out
}

func normalizeExportedResult(v any, depth int) any {
	return normalizeExportedResultSeen(v, depth, nil)
}

func normalizeExportedResultSeen(v any, depth int, seen map[exportVisitKey]struct{}) any {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case *lazyEditResult:
		if x == nil {
			return nil
		}
		key := exportVisitKey{kind: exportVisitLazyEdit, ptr: uintptr(unsafe.Pointer(x))}
		if _, active := seen[key]; active {
			return "[Circular]"
		}
		if depth > maxNormalizeDepth {
			return "[MaxDepth]"
		}
		if seen == nil {
			seen = make(map[exportVisitKey]struct{})
		}
		seen[key] = struct{}{}
		defer delete(seen, key)
		return x.toMapNormalized(depth, seen)
	case dynamicArrayUnwrapper:
		key := exportVisitKey{kind: exportVisitDynamicArray, ptr: x.exportVisitPtr()}
		if _, active := seen[key]; active {
			return "[Circular]"
		}
		if depth > maxNormalizeDepth {
			return "[MaxDepth]"
		}
		if seen == nil {
			seen = make(map[exportVisitKey]struct{})
		}
		seen[key] = struct{}{}
		defer delete(seen, key)
		return x.unwrapExported(depth, seen)
	case dynamicObjectUnwrapper:
		key := exportVisitKey{kind: exportVisitDynamicObject, ptr: x.exportVisitPtr()}
		if _, active := seen[key]; active {
			return "[Circular]"
		}
		if depth > maxNormalizeDepth {
			return "[MaxDepth]"
		}
		if seen == nil {
			seen = make(map[exportVisitKey]struct{})
		}
		seen[key] = struct{}{}
		defer delete(seen, key)
		return x.unwrapExported(depth, seen)
	case goja.Value:
		if goja.IsUndefined(x) || goja.IsNull(x) {
			return nil
		}
		if depth > maxNormalizeDepth {
			return "[MaxDepth]"
		}
		return normalizeExportedResultSeen(x.Export(), depth+1, seen)
	case map[string]any:
		if len(x) > 0 {
			key := exportVisitKey{kind: exportVisitMap, ptr: reflect.ValueOf(x).Pointer()}
			if _, active := seen[key]; active {
				return "[Circular]"
			}
			if depth > maxNormalizeDepth {
				return "[MaxDepth]"
			}
			if seen == nil {
				seen = make(map[exportVisitKey]struct{})
			}
			seen[key] = struct{}{}
			defer delete(seen, key)
			out := make(map[string]any, len(x))
			for k, val := range x {
				out[k] = normalizeExportedResultSeen(val, depth+1, seen)
			}
			return out
		}
		if depth > maxNormalizeDepth {
			return "[MaxDepth]"
		}
		return x
	case []any:
		if len(x) > 0 {
			key := exportVisitKey{kind: exportVisitSlice, ptr: reflect.ValueOf(x).Pointer(), length: len(x)}
			if _, active := seen[key]; active {
				return "[Circular]"
			}
			if depth > maxNormalizeDepth {
				return "[MaxDepth]"
			}
			if seen == nil {
				seen = make(map[exportVisitKey]struct{})
			}
			seen[key] = struct{}{}
			defer delete(seen, key)
			out := make([]any, len(x))
			for i, val := range x {
				out[i] = normalizeExportedResultSeen(val, depth+1, seen)
			}
			return out
		}
		if depth > maxNormalizeDepth {
			return "[MaxDepth]"
		}
		return x
	default:
		if depth > maxNormalizeDepth {
			return "[MaxDepth]"
		}
		return v
	}
}

func (r *lazyEditResult) hasStandardKey(key string) bool {
	switch key {
	case "ok", "changed", "file", "dryRun":
		return true
	case "occurrences":
		return !r.isLines
	case "editsApplied":
		return !r.isLines && r.isMulti
	case "startLine", "endLine":
		return r.isLines
	case "diff":
		return r.hasDiff
	default:
		return false
	}
}

func (r *lazyEditResult) Get(key string) goja.Value {
	if r.deleted != nil && r.deleted[key] {
		return nil
	}
	if r.extra != nil {
		if v, ok := r.extra[key]; ok {
			return v
		}
	}
	switch key {
	case "ok", "changed":
		return r.vm.ToValue(true)
	case "file":
		return r.vm.ToValue(r.rel)
	case "dryRun":
		return r.vm.ToValue(r.dryRun)
	case "occurrences":
		if !r.isLines {
			return r.vm.ToValue(r.occurrences)
		}
	case "editsApplied":
		if !r.isLines && r.isMulti {
			return r.vm.ToValue(r.editsApplied)
		}
	case "startLine":
		if r.isLines {
			return r.vm.ToValue(r.startLine)
		}
	case "endLine":
		if r.isLines {
			return r.vm.ToValue(r.endLine)
		}
	case "diff":
		if !r.hasDiff {
			return nil
		}
		if d := r.diffString(); d != "" {
			return r.vm.ToValue(d)
		}
		return goja.Undefined()
	}
	return nil
}

func (r *lazyEditResult) Set(key string, val goja.Value) bool {
	if r.deleted != nil {
		delete(r.deleted, key)
	}
	if r.extra == nil {
		r.extra = make(map[string]goja.Value)
	}
	r.extra[key] = val
	return true
}

func (r *lazyEditResult) Has(key string) bool {
	if r.deleted != nil && r.deleted[key] {
		return false
	}
	if r.hasStandardKey(key) {
		return true
	}
	if r.extra != nil {
		_, ok := r.extra[key]
		return ok
	}
	return false
}

func (r *lazyEditResult) Delete(key string) bool {
	if r.extra != nil {
		delete(r.extra, key)
	}
	if r.deleted == nil {
		r.deleted = make(map[string]bool)
	}
	r.deleted[key] = true
	return true
}

func (r *lazyEditResult) Keys() []string {
	keys := make([]string, 0, 8+len(r.extra))
	addIfPresent := func(k string) {
		if r.deleted == nil || !r.deleted[k] {
			keys = append(keys, k)
		}
	}
	addIfPresent("ok")
	addIfPresent("changed")
	if r.isLines {
		addIfPresent("file")
		addIfPresent("startLine")
		addIfPresent("endLine")
		addIfPresent("dryRun")
	} else {
		addIfPresent("occurrences")
		addIfPresent("file")
		addIfPresent("dryRun")
		if r.isMulti {
			addIfPresent("editsApplied")
		}
	}
	if r.hasDiff {
		addIfPresent("diff")
	}
	for k := range r.extra {
		if !r.hasStandardKey(k) {
			keys = append(keys, k)
		}
	}
	return keys
}
