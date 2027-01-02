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

func isPlainExportScalar(v any) bool {
	switch v.(type) {
	case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return true
	default:
		return false
	}
}

type exportVisitStack struct {
	inline [8]exportVisitKey
	n      int
	overflow map[exportVisitKey]struct{}
}

func (s *exportVisitStack) has(k exportVisitKey) bool {
	for i := 0; i < s.n; i++ {
		if s.inline[i] == k {
			return true
		}
	}
	if s.overflow != nil {
		_, ok := s.overflow[k]
		return ok
	}
	return false
}

func (s *exportVisitStack) push(k exportVisitKey) bool {
	if s.has(k) {
		return false
	}
	if s.overflow != nil {
		s.overflow[k] = struct{}{}
		return true
	}
	if s.n < len(s.inline) {
		s.inline[s.n] = k
		s.n++
		return true
	}
	s.overflow = make(map[exportVisitKey]struct{}, len(s.inline)+4)
	for i := 0; i < s.n; i++ {
		s.overflow[s.inline[i]] = struct{}{}
	}
	s.n = 0
	s.overflow[k] = struct{}{}
	return true
}

func (s *exportVisitStack) pop(k exportVisitKey) {
	if s.overflow != nil {
		delete(s.overflow, k)
		return
	}
	if s.n > 0 && s.inline[s.n-1] == k {
		s.n--
	}
}

func (s *exportVisitStack) toMap() map[exportVisitKey]struct{} {
	if s.overflow == nil {
		s.overflow = make(map[exportVisitKey]struct{}, s.n+4)
		for i := 0; i < s.n; i++ {
			s.overflow[s.inline[i]] = struct{}{}
		}
		s.n = 0
	}
	return s.overflow
}

func normalizeExportedResult(v any, depth int) any {
	var stack exportVisitStack
	out, _ := normalizeExportedFast(v, depth, &stack)
	return out
}

func normalizeExportedResultSeen(v any, depth int, seen map[exportVisitKey]struct{}) any {
	stack := exportVisitStack{overflow: seen}
	out, _ := normalizeExportedFast(v, depth, &stack)
	return out
}

func normalizeExportedFast(v any, depth int, stack *exportVisitStack) (any, bool) {
	if v == nil {
		return nil, false
	}
	switch x := v.(type) {
	case string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		if depth > maxNormalizeDepth {
			return "[MaxDepth]", true
		}
		return v, false
	case *lazyEditResult:
		if x == nil {
			return nil, true
		}
		key := exportVisitKey{kind: exportVisitLazyEdit, ptr: uintptr(unsafe.Pointer(x))}
		if stack.has(key) {
			return "[Circular]", true
		}
		if depth > maxNormalizeDepth {
			return "[MaxDepth]", true
		}
		seen := stack.toMap()
		seen[key] = struct{}{}
		defer delete(seen, key)
		return x.toMapNormalized(depth, seen), true
	case dynamicArrayUnwrapper:
		key := exportVisitKey{kind: exportVisitDynamicArray, ptr: x.exportVisitPtr()}
		if stack.has(key) {
			return "[Circular]", true
		}
		if depth > maxNormalizeDepth {
			return "[MaxDepth]", true
		}
		seen := stack.toMap()
		seen[key] = struct{}{}
		defer delete(seen, key)
		return x.unwrapExported(depth, seen), true
	case dynamicObjectUnwrapper:
		key := exportVisitKey{kind: exportVisitDynamicObject, ptr: x.exportVisitPtr()}
		if stack.has(key) {
			return "[Circular]", true
		}
		if depth > maxNormalizeDepth {
			return "[MaxDepth]", true
		}
		seen := stack.toMap()
		seen[key] = struct{}{}
		defer delete(seen, key)
		return x.unwrapExported(depth, seen), true
	case goja.Value:
		if goja.IsUndefined(x) || goja.IsNull(x) {
			return nil, true
		}
		if depth > maxNormalizeDepth {
			return "[MaxDepth]", true
		}
		out, _ := normalizeExportedFast(x.Export(), depth+1, stack)
		return out, true
	case map[string]any:
		if len(x) == 0 {
			if depth > maxNormalizeDepth {
				return "[MaxDepth]", true
			}
			return x, false
		}
		if depth > maxNormalizeDepth {
			key := exportVisitKey{kind: exportVisitMap, ptr: reflect.ValueOf(x).Pointer()}
			if stack.has(key) {
				return "[Circular]", true
			}
			return "[MaxDepth]", true
		}
		// Fast path: if all children are plain scalars and depth+1 <= maxNormalizeDepth,
		// no cycle or normalization change is possible; reuse x directly with zero allocations.
		childDepth := depth + 1
		hasNonScalar := false
		if childDepth <= maxNormalizeDepth {
			for _, val := range x {
				if !isPlainExportScalar(val) {
					hasNonScalar = true
					break
				}
			}
			if !hasNonScalar {
				return x, false
			}
		}
		key := exportVisitKey{kind: exportVisitMap, ptr: reflect.ValueOf(x).Pointer()}
		if !stack.push(key) {
			return "[Circular]", true
		}
		defer stack.pop(key)
		var out map[string]any
		for k, val := range x {
			if childDepth <= maxNormalizeDepth && isPlainExportScalar(val) {
				if out != nil {
					out[k] = val
				}
				continue
			}
			nv, changed := normalizeExportedFast(val, childDepth, stack)
			if changed && out == nil {
				out = make(map[string]any, len(x))
				for ek, ev := range x {
					out[ek] = ev
				}
			}
			if out != nil {
				out[k] = nv
			}
		}
		if out != nil {
			return out, true
		}
		return x, false
	case []any:
		if len(x) == 0 {
			if depth > maxNormalizeDepth {
				return "[MaxDepth]", true
			}
			return x, false
		}
		if depth > maxNormalizeDepth {
			key := exportVisitKey{kind: exportVisitSlice, ptr: reflect.ValueOf(x).Pointer(), length: len(x)}
			if stack.has(key) {
				return "[Circular]", true
			}
			return "[MaxDepth]", true
		}
		childDepth := depth + 1
		hasNonScalar := false
		if childDepth <= maxNormalizeDepth {
			for _, val := range x {
				if !isPlainExportScalar(val) {
					hasNonScalar = true
					break
				}
			}
			if !hasNonScalar {
				return x, false
			}
		}
		key := exportVisitKey{kind: exportVisitSlice, ptr: reflect.ValueOf(x).Pointer(), length: len(x)}
		if !stack.push(key) {
			return "[Circular]", true
		}
		defer stack.pop(key)
		var out []any
		for i, val := range x {
			if childDepth <= maxNormalizeDepth && isPlainExportScalar(val) {
				if out != nil {
					out[i] = val
				}
				continue
			}
			nv, changed := normalizeExportedFast(val, childDepth, stack)
			if changed && out == nil {
				out = make([]any, len(x))
				copy(out, x[:i])
			}
			if out != nil {
				out[i] = nv
			}
		}
		if out != nil {
			return out, true
		}
		return x, false
	default:
		if depth > maxNormalizeDepth {
			return "[MaxDepth]", true
		}
		return v, false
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
