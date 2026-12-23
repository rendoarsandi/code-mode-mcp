package main

import (
	"reflect"
	"sync"

	"github.com/dop251/goja"
)

var (
	mainExportPkgPath       = reflect.TypeFor[lazyEditResult]().PkgPath()
	syncLockerType          = reflect.TypeFor[sync.Locker]()
	copyableMainStructCache sync.Map // map[reflect.Type]bool
)

// isCopyableMainStruct reports whether t is a package-main struct type that
// contains no sync primitives or sync.Locker implementations (direct, embedded,
// nested, or inside fixed-size arrays), making it safe to pass by pointer into
// Goja and dereference back to a value struct on export without copying locks.
func isCopyableMainStruct(t reflect.Type) bool {
	if t == nil || t.Kind() != reflect.Struct || t.PkgPath() != mainExportPkgPath {
		return false
	}
	if cached, ok := copyableMainStructCache.Load(t); ok {
		return cached.(bool)
	}
	safe := !containsSyncPrimitive(t, make(map[reflect.Type]bool))
	copyableMainStructCache.Store(t, safe)
	return safe
}

func containsSyncPrimitive(t reflect.Type, seen map[reflect.Type]bool) bool {
	if t == nil {
		return false
	}
	if t.PkgPath() == "sync" || t.PkgPath() == "sync/atomic" {
		return true
	}
	if t.Implements(syncLockerType) || reflect.PointerTo(t).Implements(syncLockerType) {
		return true
	}
	switch t.Kind() {
	case reflect.Array:
		return containsSyncPrimitive(t.Elem(), seen)
	case reflect.Struct:
		if seen[t] {
			return false
		}
		seen[t] = true
		for i := range t.NumField() {
			if containsSyncPrimitive(t.Field(i).Type, seen) {
				return true
			}
		}
	}
	return false
}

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

func (r *lazyEditResult) toMap() map[string]any {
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
		if v == nil || goja.IsUndefined(v) {
			out[k] = nil
		} else {
			out[k] = normalizeExportedResult(v.Export(), 0)
		}
	}
	return out
}

func normalizeExportedResult(v any, depth int) any {
	if depth > 16 || v == nil {
		return v
	}
	switch x := v.(type) {
	case *lazyEditResult:
		return x.toMap()
	case map[string]any:
		for k, val := range x {
			if norm := normalizeExportedResult(val, depth+1); norm != nil {
				x[k] = norm
			}
		}
		return x
	case []any:
		for i, val := range x {
			if norm := normalizeExportedResult(val, depth+1); norm != nil {
				x[i] = norm
			}
		}
		return x
	default:
		if rv := reflect.ValueOf(v); rv.Kind() == reflect.Ptr && !rv.IsNil() {
			elem := rv.Elem()
			if isCopyableMainStruct(elem.Type()) {
				return elem.Interface()
			}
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
