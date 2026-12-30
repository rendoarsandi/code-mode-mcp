package main

import (
	"unsafe"

	"github.com/dop251/goja"
)

// dynamicObjectUnwrapper is implemented by lazy Goja DynamicObject struct views
// so normalizeExportedResultSeen can unwrap unmutated views back to their
// underlying Go structs in O(1) without map reconstruction.
type dynamicObjectUnwrapper interface {
	unwrapExported(depth int, seen map[exportVisitKey]struct{}) any
	exportVisitPtr() uintptr
	isDirty() bool
}

// lazyStructMut stores JS-side mutations and deletions for a lazy struct view.
// It is allocated lazily only when Set or Delete is called from JS.
type lazyStructMut struct {
	extra      map[string]goja.Value
	extraOrder []string
	deleted    map[string]bool
}

func (m *lazyStructMut) isDeleted(key string) bool {
	return m != nil && m.deleted != nil && m.deleted[key]
}

func (m *lazyStructMut) getExtra(key string) (goja.Value, bool) {
	if m == nil || m.extra == nil {
		return nil, false
	}
	v, ok := m.extra[key]
	return v, ok
}

func (m *lazyStructMut) hasExtra(key string) bool {
	if m == nil || m.extra == nil {
		return false
	}
	_, ok := m.extra[key]
	return ok
}

func setLazyStructProp(mut **lazyStructMut, key string, val goja.Value) bool {
	if *mut == nil {
		*mut = &lazyStructMut{}
	}
	if (*mut).deleted != nil {
		delete((*mut).deleted, key)
	}
	if (*mut).extra == nil {
		(*mut).extra = make(map[string]goja.Value)
	}
	if _, exists := (*mut).extra[key]; !exists {
		(*mut).extraOrder = append((*mut).extraOrder, key)
	}
	(*mut).extra[key] = val
	return true
}

func deleteLazyStructProp(mut **lazyStructMut, key string) bool {
	if *mut == nil {
		*mut = &lazyStructMut{}
	}
	if (*mut).extra != nil {
		if _, exists := (*mut).extra[key]; exists {
			delete((*mut).extra, key)
			for i, k := range (*mut).extraOrder {
				if k == key {
					(*mut).extraOrder = append((*mut).extraOrder[:i], (*mut).extraOrder[i+1:]...)
					break
				}
			}
		}
	}
	if (*mut).deleted == nil {
		(*mut).deleted = make(map[string]bool)
	}
	(*mut).deleted[key] = true
	return true
}

func appendExtraKeys(keys []string, mut *lazyStructMut, hasBase func(string) bool) []string {
	if mut == nil || len(mut.extraOrder) == 0 {
		return keys
	}
	for _, k := range mut.extraOrder {
		if !hasBase(k) {
			keys = append(keys, k)
		}
	}
	return keys
}

func mergeExtraExported(out map[string]any, mut *lazyStructMut, depth int, seen map[exportVisitKey]struct{}) {
	if mut == nil || len(mut.extra) == 0 {
		return
	}
	for k, v := range mut.extra {
		if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
			out[k] = nil
		} else {
			out[k] = normalizeExportedResultSeen(v.Export(), depth+1, seen)
		}
	}
}

func exportLazySlice[T any](s []T) []T {
	if len(s) == 0 {
		return []T{}
	}
	return s
}

// --- lazyGrepHit ---

var grepHitKeys = []string{"file", "line", "text"}

type lazyGrepHit struct {
	vm   *goja.Runtime
	item grepHit
	mut  *lazyStructMut
}

func (v *lazyGrepHit) exportVisitPtr() uintptr { return uintptr(unsafe.Pointer(v)) }
func (v *lazyGrepHit) isDirty() bool           { return v.mut != nil }

func (v *lazyGrepHit) hasBase(key string) bool {
	return key == "file" || key == "line" || key == "text"
}

func (v *lazyGrepHit) Get(key string) goja.Value {
	if v.mut.isDeleted(key) {
		return nil
	}
	if ev, ok := v.mut.getExtra(key); ok {
		return ev
	}
	switch key {
	case "file":
		return v.vm.ToValue(v.item.File)
	case "line":
		return v.vm.ToValue(v.item.Line)
	case "text":
		return v.vm.ToValue(v.item.Text)
	}
	return nil
}

func (v *lazyGrepHit) Set(key string, val goja.Value) bool {
	return setLazyStructProp(&v.mut, key, val)
}

func (v *lazyGrepHit) Has(key string) bool {
	if v.mut.isDeleted(key) {
		return false
	}
	return v.hasBase(key) || v.mut.hasExtra(key)
}

func (v *lazyGrepHit) Delete(key string) bool {
	return deleteLazyStructProp(&v.mut, key)
}

func (v *lazyGrepHit) Keys() []string {
	if v.mut == nil {
		return grepHitKeys
	}
	keys := make([]string, 0, len(grepHitKeys)+len(v.mut.extra))
	for _, k := range grepHitKeys {
		if !v.mut.isDeleted(k) {
			keys = append(keys, k)
		}
	}
	return appendExtraKeys(keys, v.mut, v.hasBase)
}

func (v *lazyGrepHit) unwrapExported(depth int, seen map[exportVisitKey]struct{}) any {
	if v.mut == nil {
		return v.item
	}
	out := make(map[string]any, 3+len(v.mut.extra))
	if !v.mut.isDeleted("file") {
		out["file"] = v.item.File
	}
	if !v.mut.isDeleted("line") {
		out["line"] = v.item.Line
	}
	if !v.mut.isDeleted("text") {
		out["text"] = v.item.Text
	}
	mergeExtraExported(out, v.mut, depth, seen)
	return out
}

// --- lazyGrepManyHit ---

type lazyGrepManyHit struct {
	vm   *goja.Runtime
	item grepManyHit
	mut  *lazyStructMut
}

func (v *lazyGrepManyHit) exportVisitPtr() uintptr { return uintptr(unsafe.Pointer(v)) }
func (v *lazyGrepManyHit) isDirty() bool           { return v.mut != nil }

func (v *lazyGrepManyHit) hasBase(key string) bool {
	return key == "file" || key == "line" || key == "text"
}

func (v *lazyGrepManyHit) Get(key string) goja.Value {
	if v.mut.isDeleted(key) {
		return nil
	}
	if ev, ok := v.mut.getExtra(key); ok {
		return ev
	}
	switch key {
	case "file":
		return v.vm.ToValue(v.item.File)
	case "line":
		return v.vm.ToValue(v.item.Line)
	case "text":
		return v.vm.ToValue(v.item.Text)
	}
	return nil
}

func (v *lazyGrepManyHit) Set(key string, val goja.Value) bool {
	return setLazyStructProp(&v.mut, key, val)
}

func (v *lazyGrepManyHit) Has(key string) bool {
	if v.mut.isDeleted(key) {
		return false
	}
	return v.hasBase(key) || v.mut.hasExtra(key)
}

func (v *lazyGrepManyHit) Delete(key string) bool {
	return deleteLazyStructProp(&v.mut, key)
}

func (v *lazyGrepManyHit) Keys() []string {
	if v.mut == nil {
		return grepHitKeys
	}
	keys := make([]string, 0, len(grepHitKeys)+len(v.mut.extra))
	for _, k := range grepHitKeys {
		if !v.mut.isDeleted(k) {
			keys = append(keys, k)
		}
	}
	return appendExtraKeys(keys, v.mut, v.hasBase)
}

func (v *lazyGrepManyHit) unwrapExported(depth int, seen map[exportVisitKey]struct{}) any {
	if v.mut == nil {
		return v.item
	}
	out := make(map[string]any, 3+len(v.mut.extra))
	if !v.mut.isDeleted("file") {
		out["file"] = v.item.File
	}
	if !v.mut.isDeleted("line") {
		out["line"] = v.item.Line
	}
	if !v.mut.isDeleted("text") {
		out["text"] = v.item.Text
	}
	mergeExtraExported(out, v.mut, depth, seen)
	return out
}

// --- lazyGrepManyResult ---

var grepManyResultBaseKeys = []string{"pattern", "count", "hits"}

type lazyGrepManyResult struct {
	vm      *goja.Runtime
	item    grepManyResult
	mut     *lazyStructMut
	hitsVal *goja.Object
	hitsDyn *typedDynamicArray[grepManyHit]
}

func (v *lazyGrepManyResult) exportVisitPtr() uintptr { return uintptr(unsafe.Pointer(v)) }
func (v *lazyGrepManyResult) isDirty() bool {
	return v.mut != nil || (v.hitsDyn != nil && v.hitsDyn.isDirty())
}

func (v *lazyGrepManyResult) hasBase(key string) bool {
	switch key {
	case "pattern", "count", "hits":
		return true
	case "name":
		return v.item.Name != ""
	case "truncated":
		return v.item.Truncated
	case "skippedLargeFiles":
		return v.item.SkippedLargeFiles != 0
	}
	return false
}

func (v *lazyGrepManyResult) Get(key string) goja.Value {
	if v.mut.isDeleted(key) {
		return nil
	}
	if ev, ok := v.mut.getExtra(key); ok {
		return ev
	}
	switch key {
	case "pattern":
		return v.vm.ToValue(v.item.Pattern)
	case "name":
		if v.item.Name != "" {
			return v.vm.ToValue(v.item.Name)
		}
	case "count":
		return v.vm.ToValue(v.item.Count)
	case "truncated":
		if v.item.Truncated {
			return v.vm.ToValue(true)
		}
	case "skippedLargeFiles":
		if v.item.SkippedLargeFiles != 0 {
			return v.vm.ToValue(v.item.SkippedLargeFiles)
		}
	case "hits":
		if v.hitsVal == nil {
			v.hitsVal, v.hitsDyn = newTypedDynamicArrayWithBackend(v.vm, v.item.Hits, jsGrepManyHitVal, true)
		}
		return v.hitsVal
	}
	return nil
}

func (v *lazyGrepManyResult) Set(key string, val goja.Value) bool {
	return setLazyStructProp(&v.mut, key, val)
}

func (v *lazyGrepManyResult) Has(key string) bool {
	if v.mut.isDeleted(key) {
		return false
	}
	return v.hasBase(key) || v.mut.hasExtra(key)
}

func (v *lazyGrepManyResult) Delete(key string) bool {
	return deleteLazyStructProp(&v.mut, key)
}

func (v *lazyGrepManyResult) Keys() []string {
	if v.mut == nil && v.item.Name == "" && !v.item.Truncated && v.item.SkippedLargeFiles == 0 {
		return grepManyResultBaseKeys
	}
	extraLen := 0
	if v.mut != nil {
		extraLen = len(v.mut.extra)
	}
	keys := make([]string, 0, 6+extraLen)
	add := func(k string) {
		if !v.mut.isDeleted(k) {
			keys = append(keys, k)
		}
	}
	add("pattern")
	if v.item.Name != "" {
		add("name")
	}
	add("count")
	if v.item.Truncated {
		add("truncated")
	}
	if v.item.SkippedLargeFiles != 0 {
		add("skippedLargeFiles")
	}
	add("hits")
	return appendExtraKeys(keys, v.mut, v.hasBase)
}

func (v *lazyGrepManyResult) unwrapExported(depth int, seen map[exportVisitKey]struct{}) any {
	if !v.isDirty() {
		return v.item
	}
	extraLen := 0
	if v.mut != nil {
		extraLen = len(v.mut.extra)
	}
	out := make(map[string]any, 6+extraLen)
	if !v.mut.isDeleted("pattern") {
		out["pattern"] = v.item.Pattern
	}
	if v.item.Name != "" && !v.mut.isDeleted("name") {
		out["name"] = v.item.Name
	}
	if !v.mut.isDeleted("count") {
		out["count"] = v.item.Count
	}
	if v.item.Truncated && !v.mut.isDeleted("truncated") {
		out["truncated"] = true
	}
	if v.item.SkippedLargeFiles != 0 && !v.mut.isDeleted("skippedLargeFiles") {
		out["skippedLargeFiles"] = v.item.SkippedLargeFiles
	}
	if !v.mut.isDeleted("hits") {
		if v.hitsDyn != nil && v.hitsDyn.isDirty() {
			out["hits"] = normalizeExportedResultSeen(v.hitsDyn, depth+1, seen)
		} else {
			out["hits"] = exportLazySlice(v.item.Hits)
		}
	}
	mergeExtraExported(out, v.mut, depth, seen)
	return out
}

// --- lazySymHit ---

var symHitBaseKeys = []string{"file", "name", "kind", "line", "endLine"}

type lazySymHit struct {
	vm   *goja.Runtime
	item symHit
	mut  *lazyStructMut
}

func (v *lazySymHit) exportVisitPtr() uintptr { return uintptr(unsafe.Pointer(v)) }
func (v *lazySymHit) isDirty() bool           { return v.mut != nil }

func (v *lazySymHit) hasBase(key string) bool {
	switch key {
	case "file", "name", "kind", "line", "endLine":
		return true
	case "receiver":
		return v.item.Receiver != ""
	case "signature":
		return v.item.Signature != ""
	case "truncated":
		return v.item.Truncated
	case "text":
		return v.item.Text != ""
	}
	return false
}

func (v *lazySymHit) Get(key string) goja.Value {
	if v.mut.isDeleted(key) {
		return nil
	}
	if ev, ok := v.mut.getExtra(key); ok {
		return ev
	}
	switch key {
	case "file":
		return v.vm.ToValue(v.item.File)
	case "name":
		return v.vm.ToValue(v.item.Name)
	case "kind":
		return v.vm.ToValue(v.item.Kind)
	case "receiver":
		if v.item.Receiver != "" {
			return v.vm.ToValue(v.item.Receiver)
		}
	case "signature":
		if v.item.Signature != "" {
			return v.vm.ToValue(v.item.Signature)
		}
	case "line":
		return v.vm.ToValue(v.item.Line)
	case "endLine":
		return v.vm.ToValue(v.item.EndLine)
	case "truncated":
		if v.item.Truncated {
			return v.vm.ToValue(true)
		}
	case "text":
		if v.item.Text != "" {
			return v.vm.ToValue(v.item.Text)
		}
	}
	return nil
}

func (v *lazySymHit) Set(key string, val goja.Value) bool {
	return setLazyStructProp(&v.mut, key, val)
}

func (v *lazySymHit) Has(key string) bool {
	if v.mut.isDeleted(key) {
		return false
	}
	return v.hasBase(key) || v.mut.hasExtra(key)
}

func (v *lazySymHit) Delete(key string) bool {
	return deleteLazyStructProp(&v.mut, key)
}

func (v *lazySymHit) Keys() []string {
	if v.mut == nil && v.item.Receiver == "" && v.item.Signature == "" && !v.item.Truncated && v.item.Text == "" {
		return symHitBaseKeys
	}
	extraLen := 0
	if v.mut != nil {
		extraLen = len(v.mut.extra)
	}
	keys := make([]string, 0, 9+extraLen)
	add := func(k string) {
		if !v.mut.isDeleted(k) {
			keys = append(keys, k)
		}
	}
	add("file")
	add("name")
	add("kind")
	if v.item.Receiver != "" {
		add("receiver")
	}
	if v.item.Signature != "" {
		add("signature")
	}
	add("line")
	add("endLine")
	if v.item.Truncated {
		add("truncated")
	}
	if v.item.Text != "" {
		add("text")
	}
	return appendExtraKeys(keys, v.mut, v.hasBase)
}

func (v *lazySymHit) unwrapExported(depth int, seen map[exportVisitKey]struct{}) any {
	if v.mut == nil {
		return v.item
	}
	out := make(map[string]any, 9+len(v.mut.extra))
	if !v.mut.isDeleted("file") {
		out["file"] = v.item.File
	}
	if !v.mut.isDeleted("name") {
		out["name"] = v.item.Name
	}
	if !v.mut.isDeleted("kind") {
		out["kind"] = v.item.Kind
	}
	if v.item.Receiver != "" && !v.mut.isDeleted("receiver") {
		out["receiver"] = v.item.Receiver
	}
	if v.item.Signature != "" && !v.mut.isDeleted("signature") {
		out["signature"] = v.item.Signature
	}
	if !v.mut.isDeleted("line") {
		out["line"] = v.item.Line
	}
	if !v.mut.isDeleted("endLine") {
		out["endLine"] = v.item.EndLine
	}
	if v.item.Truncated && !v.mut.isDeleted("truncated") {
		out["truncated"] = true
	}
	if v.item.Text != "" && !v.mut.isDeleted("text") {
		out["text"] = v.item.Text
	}
	mergeExtraExported(out, v.mut, depth, seen)
	return out
}

// --- lazyCallerEntry ---

var callerEntryBaseKeys = []string{"file", "caller", "startLine", "endLine", "hitLines", "snippets"}

type lazyCallerEntry struct {
	vm          *goja.Runtime
	item        callerEntry
	mut         *lazyStructMut
	hitLinesVal *goja.Object
	hitLinesDyn *typedDynamicArray[int]
	snippetsVal *goja.Object
	snippetsDyn *typedDynamicArray[string]
}

func (v *lazyCallerEntry) exportVisitPtr() uintptr { return uintptr(unsafe.Pointer(v)) }
func (v *lazyCallerEntry) isDirty() bool {
	return v.mut != nil || (v.hitLinesDyn != nil && v.hitLinesDyn.isDirty()) || (v.snippetsDyn != nil && v.snippetsDyn.isDirty())
}

func (v *lazyCallerEntry) hasBase(key string) bool {
	switch key {
	case "file", "caller", "startLine", "endLine", "hitLines", "snippets":
		return true
	case "receiver":
		return v.item.Receiver != ""
	case "text":
		return v.item.Text != ""
	}
	return false
}

func (v *lazyCallerEntry) Get(key string) goja.Value {
	if v.mut.isDeleted(key) {
		return nil
	}
	if ev, ok := v.mut.getExtra(key); ok {
		return ev
	}
	switch key {
	case "file":
		return v.vm.ToValue(v.item.File)
	case "caller":
		return v.vm.ToValue(v.item.Caller)
	case "receiver":
		if v.item.Receiver != "" {
			return v.vm.ToValue(v.item.Receiver)
		}
	case "startLine":
		return v.vm.ToValue(v.item.StartLine)
	case "endLine":
		return v.vm.ToValue(v.item.EndLine)
	case "hitLines":
		if v.hitLinesVal == nil {
			v.hitLinesVal, v.hitLinesDyn = newTypedDynamicArrayWithBackend(v.vm, v.item.HitLines, jsIntVal, false)
		}
		return v.hitLinesVal
	case "snippets":
		if v.snippetsVal == nil {
			v.snippetsVal, v.snippetsDyn = newTypedDynamicArrayWithBackend(v.vm, v.item.Snippets, jsStringVal, false)
		}
		return v.snippetsVal
	case "text":
		if v.item.Text != "" {
			return v.vm.ToValue(v.item.Text)
		}
	}
	return nil
}

func (v *lazyCallerEntry) Set(key string, val goja.Value) bool {
	return setLazyStructProp(&v.mut, key, val)
}

func (v *lazyCallerEntry) Has(key string) bool {
	if v.mut.isDeleted(key) {
		return false
	}
	return v.hasBase(key) || v.mut.hasExtra(key)
}

func (v *lazyCallerEntry) Delete(key string) bool {
	return deleteLazyStructProp(&v.mut, key)
}

func (v *lazyCallerEntry) Keys() []string {
	if v.mut == nil && v.item.Receiver == "" && v.item.Text == "" {
		return callerEntryBaseKeys
	}
	extraLen := 0
	if v.mut != nil {
		extraLen = len(v.mut.extra)
	}
	keys := make([]string, 0, 8+extraLen)
	add := func(k string) {
		if !v.mut.isDeleted(k) {
			keys = append(keys, k)
		}
	}
	add("file")
	add("caller")
	if v.item.Receiver != "" {
		add("receiver")
	}
	add("startLine")
	add("endLine")
	add("hitLines")
	add("snippets")
	if v.item.Text != "" {
		add("text")
	}
	return appendExtraKeys(keys, v.mut, v.hasBase)
}

func (v *lazyCallerEntry) unwrapExported(depth int, seen map[exportVisitKey]struct{}) any {
	if !v.isDirty() {
		return v.item
	}
	extraLen := 0
	if v.mut != nil {
		extraLen = len(v.mut.extra)
	}
	out := make(map[string]any, 8+extraLen)
	if !v.mut.isDeleted("file") {
		out["file"] = v.item.File
	}
	if !v.mut.isDeleted("caller") {
		out["caller"] = v.item.Caller
	}
	if v.item.Receiver != "" && !v.mut.isDeleted("receiver") {
		out["receiver"] = v.item.Receiver
	}
	if !v.mut.isDeleted("startLine") {
		out["startLine"] = v.item.StartLine
	}
	if !v.mut.isDeleted("endLine") {
		out["endLine"] = v.item.EndLine
	}
	if !v.mut.isDeleted("hitLines") {
		if v.hitLinesDyn != nil && v.hitLinesDyn.isDirty() {
			out["hitLines"] = normalizeExportedResultSeen(v.hitLinesDyn, depth+1, seen)
		} else {
			out["hitLines"] = exportLazySlice(v.item.HitLines)
		}
	}
	if !v.mut.isDeleted("snippets") {
		if v.snippetsDyn != nil && v.snippetsDyn.isDirty() {
			out["snippets"] = normalizeExportedResultSeen(v.snippetsDyn, depth+1, seen)
		} else {
			out["snippets"] = exportLazySlice(v.item.Snippets)
		}
	}
	if v.item.Text != "" && !v.mut.isDeleted("text") {
		out["text"] = v.item.Text
	}
	mergeExtraExported(out, v.mut, depth, seen)
	return out
}

// --- lazyGrepFnEntry ---

var grepFnEntryBaseKeys = []string{"found", "file", "symbol", "startLine", "endLine", "hitLines", "text"}

type lazyGrepFnEntry struct {
	vm          *goja.Runtime
	item        *grepFnEntry
	mut         *lazyStructMut
	hitLinesVal *goja.Object
	hitLinesDyn *typedDynamicArray[int]
}

func (v *lazyGrepFnEntry) exportVisitPtr() uintptr { return uintptr(unsafe.Pointer(v)) }
func (v *lazyGrepFnEntry) isDirty() bool {
	return v.mut != nil || (v.hitLinesDyn != nil && v.hitLinesDyn.isDirty())
}

func (v *lazyGrepFnEntry) hasBase(key string) bool {
	switch key {
	case "found", "file", "symbol", "startLine", "endLine", "hitLines", "text":
		return true
	case "receiver":
		return v.item.Receiver != ""
	case "signature":
		return v.item.Signature != ""
	case "truncated":
		return v.item.Truncated
	}
	return false
}

func (v *lazyGrepFnEntry) Get(key string) goja.Value {
	if v.mut.isDeleted(key) {
		return nil
	}
	if ev, ok := v.mut.getExtra(key); ok {
		return ev
	}
	switch key {
	case "found":
		return v.vm.ToValue(v.item.Found)
	case "file":
		return v.vm.ToValue(v.item.File)
	case "symbol":
		return v.vm.ToValue(v.item.Symbol)
	case "receiver":
		if v.item.Receiver != "" {
			return v.vm.ToValue(v.item.Receiver)
		}
	case "signature":
		if v.item.Signature != "" {
			return v.vm.ToValue(v.item.Signature)
		}
	case "startLine":
		return v.vm.ToValue(v.item.StartLine)
	case "endLine":
		return v.vm.ToValue(v.item.EndLine)
	case "hitLines":
		if v.hitLinesVal == nil {
			v.hitLinesVal, v.hitLinesDyn = newTypedDynamicArrayWithBackend(v.vm, v.item.HitLines, jsIntVal, false)
		}
		return v.hitLinesVal
	case "truncated":
		if v.item.Truncated {
			return v.vm.ToValue(true)
		}
	case "text":
		return v.vm.ToValue(v.item.Text)
	}
	return nil
}

func (v *lazyGrepFnEntry) Set(key string, val goja.Value) bool {
	return setLazyStructProp(&v.mut, key, val)
}

func (v *lazyGrepFnEntry) Has(key string) bool {
	if v.mut.isDeleted(key) {
		return false
	}
	return v.hasBase(key) || v.mut.hasExtra(key)
}

func (v *lazyGrepFnEntry) Delete(key string) bool {
	return deleteLazyStructProp(&v.mut, key)
}

func (v *lazyGrepFnEntry) Keys() []string {
	if v.mut == nil && v.item.Receiver == "" && v.item.Signature == "" && !v.item.Truncated {
		return grepFnEntryBaseKeys
	}
	extraLen := 0
	if v.mut != nil {
		extraLen = len(v.mut.extra)
	}
	keys := make([]string, 0, 10+extraLen)
	add := func(k string) {
		if !v.mut.isDeleted(k) {
			keys = append(keys, k)
		}
	}
	add("found")
	add("file")
	add("symbol")
	if v.item.Receiver != "" {
		add("receiver")
	}
	if v.item.Signature != "" {
		add("signature")
	}
	add("startLine")
	add("endLine")
	add("hitLines")
	if v.item.Truncated {
		add("truncated")
	}
	add("text")
	return appendExtraKeys(keys, v.mut, v.hasBase)
}

func (v *lazyGrepFnEntry) unwrapExported(depth int, seen map[exportVisitKey]struct{}) any {
	if !v.isDirty() {
		return v.item
	}
	extraLen := 0
	if v.mut != nil {
		extraLen = len(v.mut.extra)
	}
	out := make(map[string]any, 10+extraLen)
	if !v.mut.isDeleted("found") {
		out["found"] = v.item.Found
	}
	if !v.mut.isDeleted("file") {
		out["file"] = v.item.File
	}
	if !v.mut.isDeleted("symbol") {
		out["symbol"] = v.item.Symbol
	}
	if v.item.Receiver != "" && !v.mut.isDeleted("receiver") {
		out["receiver"] = v.item.Receiver
	}
	if v.item.Signature != "" && !v.mut.isDeleted("signature") {
		out["signature"] = v.item.Signature
	}
	if !v.mut.isDeleted("startLine") {
		out["startLine"] = v.item.StartLine
	}
	if !v.mut.isDeleted("endLine") {
		out["endLine"] = v.item.EndLine
	}
	if !v.mut.isDeleted("hitLines") {
		if v.hitLinesDyn != nil && v.hitLinesDyn.isDirty() {
			out["hitLines"] = normalizeExportedResultSeen(v.hitLinesDyn, depth+1, seen)
		} else {
			out["hitLines"] = exportLazySlice(v.item.HitLines)
		}
	}
	if v.item.Truncated && !v.mut.isDeleted("truncated") {
		out["truncated"] = true
	}
	if !v.mut.isDeleted("text") {
		out["text"] = v.item.Text
	}
	mergeExtraExported(out, v.mut, depth, seen)
	return out
}

// --- lazyReadManyResult ---

type lazyReadManyResult struct {
	vm   *goja.Runtime
	item readManyResult
	mut  *lazyStructMut
}

func (v *lazyReadManyResult) exportVisitPtr() uintptr { return uintptr(unsafe.Pointer(v)) }
func (v *lazyReadManyResult) isDirty() bool           { return v.mut != nil }

func (v *lazyReadManyResult) hasBase(key string) bool {
	switch key {
	case "path", "exists":
		return true
	case "size":
		return v.item.Size != 0
	case "lines":
		return v.item.Lines != 0
	case "startLine":
		return v.item.StartLine != 0
	case "endLine":
		return v.item.EndLine != 0
	case "text":
		return v.item.Text != ""
	case "truncated":
		return v.item.Truncated
	case "error":
		return v.item.Error != ""
	}
	return false
}

func (v *lazyReadManyResult) Get(key string) goja.Value {
	if v.mut.isDeleted(key) {
		return nil
	}
	if ev, ok := v.mut.getExtra(key); ok {
		return ev
	}
	switch key {
	case "path":
		return v.vm.ToValue(v.item.Path)
	case "exists":
		return v.vm.ToValue(v.item.Exists)
	case "size":
		if v.item.Size != 0 {
			return v.vm.ToValue(v.item.Size)
		}
	case "lines":
		if v.item.Lines != 0 {
			return v.vm.ToValue(v.item.Lines)
		}
	case "startLine":
		if v.item.StartLine != 0 {
			return v.vm.ToValue(v.item.StartLine)
		}
	case "endLine":
		if v.item.EndLine != 0 {
			return v.vm.ToValue(v.item.EndLine)
		}
	case "text":
		if v.item.Text != "" {
			return v.vm.ToValue(v.item.Text)
		}
	case "truncated":
		if v.item.Truncated {
			return v.vm.ToValue(true)
		}
	case "error":
		if v.item.Error != "" {
			return v.vm.ToValue(v.item.Error)
		}
	}
	return nil
}

func (v *lazyReadManyResult) Set(key string, val goja.Value) bool {
	return setLazyStructProp(&v.mut, key, val)
}

func (v *lazyReadManyResult) Has(key string) bool {
	if v.mut.isDeleted(key) {
		return false
	}
	return v.hasBase(key) || v.mut.hasExtra(key)
}

func (v *lazyReadManyResult) Delete(key string) bool {
	return deleteLazyStructProp(&v.mut, key)
}

func (v *lazyReadManyResult) Keys() []string {
	extraLen := 0
	if v.mut != nil {
		extraLen = len(v.mut.extra)
	}
	keys := make([]string, 0, 9+extraLen)
	add := func(k string) {
		if !v.mut.isDeleted(k) {
			keys = append(keys, k)
		}
	}
	add("path")
	add("exists")
	if v.item.Size != 0 {
		add("size")
	}
	if v.item.Lines != 0 {
		add("lines")
	}
	if v.item.StartLine != 0 {
		add("startLine")
	}
	if v.item.EndLine != 0 {
		add("endLine")
	}
	if v.item.Text != "" {
		add("text")
	}
	if v.item.Truncated {
		add("truncated")
	}
	if v.item.Error != "" {
		add("error")
	}
	return appendExtraKeys(keys, v.mut, v.hasBase)
}

func (v *lazyReadManyResult) unwrapExported(depth int, seen map[exportVisitKey]struct{}) any {
	if v.mut == nil {
		return v.item
	}
	out := make(map[string]any, 9+len(v.mut.extra))
	if !v.mut.isDeleted("path") {
		out["path"] = v.item.Path
	}
	if !v.mut.isDeleted("exists") {
		out["exists"] = v.item.Exists
	}
	if v.item.Size != 0 && !v.mut.isDeleted("size") {
		out["size"] = v.item.Size
	}
	if v.item.Lines != 0 && !v.mut.isDeleted("lines") {
		out["lines"] = v.item.Lines
	}
	if v.item.StartLine != 0 && !v.mut.isDeleted("startLine") {
		out["startLine"] = v.item.StartLine
	}
	if v.item.EndLine != 0 && !v.mut.isDeleted("endLine") {
		out["endLine"] = v.item.EndLine
	}
	if v.item.Text != "" && !v.mut.isDeleted("text") {
		out["text"] = v.item.Text
	}
	if v.item.Truncated && !v.mut.isDeleted("truncated") {
		out["truncated"] = true
	}
	if v.item.Error != "" && !v.mut.isDeleted("error") {
		out["error"] = v.item.Error
	}
	mergeExtraExported(out, v.mut, depth, seen)
	return out
}

// --- lazyZipEntryInfo ---

var zipEntryInfoKeys = []string{"name", "size", "compressedSize", "isDir"}

type lazyZipEntryInfo struct {
	vm   *goja.Runtime
	item zipEntryInfo
	mut  *lazyStructMut
}

func (v *lazyZipEntryInfo) exportVisitPtr() uintptr { return uintptr(unsafe.Pointer(v)) }
func (v *lazyZipEntryInfo) isDirty() bool           { return v.mut != nil }

func (v *lazyZipEntryInfo) hasBase(key string) bool {
	return key == "name" || key == "size" || key == "compressedSize" || key == "isDir"
}

func (v *lazyZipEntryInfo) Get(key string) goja.Value {
	if v.mut.isDeleted(key) {
		return nil
	}
	if ev, ok := v.mut.getExtra(key); ok {
		return ev
	}
	switch key {
	case "name":
		return v.vm.ToValue(v.item.Name)
	case "size":
		return v.vm.ToValue(v.item.Size)
	case "compressedSize":
		return v.vm.ToValue(v.item.CompressedSize)
	case "isDir":
		return v.vm.ToValue(v.item.IsDir)
	}
	return nil
}

func (v *lazyZipEntryInfo) Set(key string, val goja.Value) bool {
	return setLazyStructProp(&v.mut, key, val)
}

func (v *lazyZipEntryInfo) Has(key string) bool {
	if v.mut.isDeleted(key) {
		return false
	}
	return v.hasBase(key) || v.mut.hasExtra(key)
}

func (v *lazyZipEntryInfo) Delete(key string) bool {
	return deleteLazyStructProp(&v.mut, key)
}

func (v *lazyZipEntryInfo) Keys() []string {
	if v.mut == nil {
		return zipEntryInfoKeys
	}
	keys := make([]string, 0, len(zipEntryInfoKeys)+len(v.mut.extra))
	for _, k := range zipEntryInfoKeys {
		if !v.mut.isDeleted(k) {
			keys = append(keys, k)
		}
	}
	return appendExtraKeys(keys, v.mut, v.hasBase)
}

func (v *lazyZipEntryInfo) unwrapExported(depth int, seen map[exportVisitKey]struct{}) any {
	if v.mut == nil {
		return v.item
	}
	out := make(map[string]any, 4+len(v.mut.extra))
	if !v.mut.isDeleted("name") {
		out["name"] = v.item.Name
	}
	if !v.mut.isDeleted("size") {
		out["size"] = v.item.Size
	}
	if !v.mut.isDeleted("compressedSize") {
		out["compressedSize"] = v.item.CompressedSize
	}
	if !v.mut.isDeleted("isDir") {
		out["isDir"] = v.item.IsDir
	}
	mergeExtraExported(out, v.mut, depth, seen)
	return out
}

// --- lazyReadFnResult ---

type lazyReadFnResult struct {
	vm             *goja.Runtime
	item           readFnResult
	mut            *lazyStructMut
	matchesVal     *goja.Object
	matchesDyn     *typedDynamicArray[int]
	suggestionsVal *goja.Object
	suggestionsDyn *typedDynamicArray[string]
}

func (v *lazyReadFnResult) exportVisitPtr() uintptr { return uintptr(unsafe.Pointer(v)) }
func (v *lazyReadFnResult) isDirty() bool {
	return v.mut != nil || (v.matchesDyn != nil && v.matchesDyn.isDirty()) || (v.suggestionsDyn != nil && v.suggestionsDyn.isDirty())
}

func (v *lazyReadFnResult) hasBase(key string) bool {
	switch key {
	case "found", "file", "symbol":
		return true
	case "receiver":
		return v.item.Receiver != ""
	case "signature":
		return v.item.Signature != ""
	case "startLine":
		return v.item.StartLine != 0
	case "endLine":
		return v.item.EndLine != 0
	case "truncated":
		return v.item.Truncated
	case "text":
		return v.item.Text != ""
	case "matches":
		return len(v.item.Matches) > 0
	case "suggestions":
		return len(v.item.Suggestions) > 0
	}
	return false
}

func (v *lazyReadFnResult) Get(key string) goja.Value {
	if v.mut.isDeleted(key) {
		return nil
	}
	if ev, ok := v.mut.getExtra(key); ok {
		return ev
	}
	switch key {
	case "found":
		return v.vm.ToValue(v.item.Found)
	case "file":
		return v.vm.ToValue(v.item.File)
	case "symbol":
		return v.vm.ToValue(v.item.Symbol)
	case "receiver":
		if v.item.Receiver != "" {
			return v.vm.ToValue(v.item.Receiver)
		}
	case "signature":
		if v.item.Signature != "" {
			return v.vm.ToValue(v.item.Signature)
		}
	case "startLine":
		if v.item.StartLine != 0 {
			return v.vm.ToValue(v.item.StartLine)
		}
	case "endLine":
		if v.item.EndLine != 0 {
			return v.vm.ToValue(v.item.EndLine)
		}
	case "truncated":
		if v.item.Truncated {
			return v.vm.ToValue(true)
		}
	case "text":
		if v.item.Text != "" {
			return v.vm.ToValue(v.item.Text)
		}
	case "matches":
		if len(v.item.Matches) > 0 {
			if v.matchesVal == nil {
				v.matchesVal, v.matchesDyn = newTypedDynamicArrayWithBackend(v.vm, v.item.Matches, jsIntVal, false)
			}
			return v.matchesVal
		}
	case "suggestions":
		if len(v.item.Suggestions) > 0 {
			if v.suggestionsVal == nil {
				v.suggestionsVal, v.suggestionsDyn = newTypedDynamicArrayWithBackend(v.vm, v.item.Suggestions, jsStringVal, false)
			}
			return v.suggestionsVal
		}
	}
	return nil
}

func (v *lazyReadFnResult) Set(key string, val goja.Value) bool {
	return setLazyStructProp(&v.mut, key, val)
}

func (v *lazyReadFnResult) Has(key string) bool {
	if v.mut.isDeleted(key) {
		return false
	}
	return v.hasBase(key) || v.mut.hasExtra(key)
}

func (v *lazyReadFnResult) Delete(key string) bool {
	return deleteLazyStructProp(&v.mut, key)
}

func (v *lazyReadFnResult) Keys() []string {
	extraLen := 0
	if v.mut != nil {
		extraLen = len(v.mut.extra)
	}
	keys := make([]string, 0, 11+extraLen)
	add := func(k string) {
		if !v.mut.isDeleted(k) {
			keys = append(keys, k)
		}
	}
	add("found")
	add("file")
	add("symbol")
	if v.item.Receiver != "" {
		add("receiver")
	}
	if v.item.Signature != "" {
		add("signature")
	}
	if v.item.StartLine != 0 {
		add("startLine")
	}
	if v.item.EndLine != 0 {
		add("endLine")
	}
	if v.item.Truncated {
		add("truncated")
	}
	if v.item.Text != "" {
		add("text")
	}
	if len(v.item.Matches) > 0 {
		add("matches")
	}
	if len(v.item.Suggestions) > 0 {
		add("suggestions")
	}
	return appendExtraKeys(keys, v.mut, v.hasBase)
}

func (v *lazyReadFnResult) unwrapExported(depth int, seen map[exportVisitKey]struct{}) any {
	if !v.isDirty() {
		return v.item
	}
	extraLen := 0
	if v.mut != nil {
		extraLen = len(v.mut.extra)
	}
	out := make(map[string]any, 11+extraLen)
	if !v.mut.isDeleted("found") {
		out["found"] = v.item.Found
	}
	if !v.mut.isDeleted("file") {
		out["file"] = v.item.File
	}
	if !v.mut.isDeleted("symbol") {
		out["symbol"] = v.item.Symbol
	}
	if v.item.Receiver != "" && !v.mut.isDeleted("receiver") {
		out["receiver"] = v.item.Receiver
	}
	if v.item.Signature != "" && !v.mut.isDeleted("signature") {
		out["signature"] = v.item.Signature
	}
	if v.item.StartLine != 0 && !v.mut.isDeleted("startLine") {
		out["startLine"] = v.item.StartLine
	}
	if v.item.EndLine != 0 && !v.mut.isDeleted("endLine") {
		out["endLine"] = v.item.EndLine
	}
	if v.item.Truncated && !v.mut.isDeleted("truncated") {
		out["truncated"] = true
	}
	if v.item.Text != "" && !v.mut.isDeleted("text") {
		out["text"] = v.item.Text
	}
	if len(v.item.Matches) > 0 && !v.mut.isDeleted("matches") {
		if v.matchesDyn != nil && v.matchesDyn.isDirty() {
			out["matches"] = normalizeExportedResultSeen(v.matchesDyn, depth+1, seen)
		} else {
			out["matches"] = v.item.Matches
		}
	}
	if len(v.item.Suggestions) > 0 && !v.mut.isDeleted("suggestions") {
		if v.suggestionsDyn != nil && v.suggestionsDyn.isDirty() {
			out["suggestions"] = normalizeExportedResultSeen(v.suggestionsDyn, depth+1, seen)
		} else {
			out["suggestions"] = v.item.Suggestions
		}
	}
	mergeExtraExported(out, v.mut, depth, seen)
	return out
}

// Element converters used by typedDynamicArray[T].

func jsStringVal(vm *goja.Runtime, s string) goja.Value {
	return vm.ToValue(s)
}

func jsIntVal(vm *goja.Runtime, n int) goja.Value {
	return vm.ToValue(n)
}

func jsGrepHitVal(vm *goja.Runtime, item grepHit) goja.Value {
	return vm.NewDynamicObject(&lazyGrepHit{vm: vm, item: item})
}

func jsGrepManyHitVal(vm *goja.Runtime, item grepManyHit) goja.Value {
	return vm.NewDynamicObject(&lazyGrepManyHit{vm: vm, item: item})
}

func jsGrepManyResultVal(vm *goja.Runtime, item grepManyResult) goja.Value {
	return vm.NewDynamicObject(&lazyGrepManyResult{vm: vm, item: item})
}

func jsSymHitVal(vm *goja.Runtime, item symHit) goja.Value {
	return vm.NewDynamicObject(&lazySymHit{vm: vm, item: item})
}

func jsCallerEntryValueVal(vm *goja.Runtime, item callerEntry) goja.Value {
	return vm.NewDynamicObject(&lazyCallerEntry{vm: vm, item: item})
}

func jsCallerEntryVal(vm *goja.Runtime, item *callerEntry) goja.Value {
	if item == nil {
		return goja.Null()
	}
	return vm.NewDynamicObject(&lazyCallerEntry{vm: vm, item: *item})
}

func jsGrepFnEntryVal(vm *goja.Runtime, item *grepFnEntry) goja.Value {
	if item == nil {
		return goja.Null()
	}
	return vm.NewDynamicObject(&lazyGrepFnEntry{vm: vm, item: item})
}

func jsReadManyResultVal(vm *goja.Runtime, item readManyResult) goja.Value {
	return vm.NewDynamicObject(&lazyReadManyResult{vm: vm, item: item})
}

// --- lazyZipGrepHit ---

var zipGrepHitKeys = []string{"entry", "line", "text"}

type lazyZipGrepHit struct {
	vm   *goja.Runtime
	item zipGrepHit
	mut  *lazyStructMut
}

func (v *lazyZipGrepHit) exportVisitPtr() uintptr { return uintptr(unsafe.Pointer(v)) }
func (v *lazyZipGrepHit) isDirty() bool           { return v.mut != nil }

func (v *lazyZipGrepHit) hasBase(key string) bool {
	return key == "entry" || key == "line" || key == "text"
}

func (v *lazyZipGrepHit) Get(key string) goja.Value {
	if v.mut.isDeleted(key) {
		return nil
	}
	if ev, ok := v.mut.getExtra(key); ok {
		return ev
	}
	switch key {
	case "entry":
		return v.vm.ToValue(v.item.Entry)
	case "line":
		return v.vm.ToValue(v.item.Line)
	case "text":
		return v.vm.ToValue(v.item.Text)
	}
	return nil
}

func (v *lazyZipGrepHit) Set(key string, val goja.Value) bool {
	return setLazyStructProp(&v.mut, key, val)
}

func (v *lazyZipGrepHit) Has(key string) bool {
	if v.mut.isDeleted(key) {
		return false
	}
	return v.hasBase(key) || v.mut.hasExtra(key)
}

func (v *lazyZipGrepHit) Delete(key string) bool {
	return deleteLazyStructProp(&v.mut, key)
}

func (v *lazyZipGrepHit) Keys() []string {
	if v.mut == nil {
		return zipGrepHitKeys
	}
	keys := make([]string, 0, len(zipGrepHitKeys)+len(v.mut.extra))
	for _, k := range zipGrepHitKeys {
		if !v.mut.isDeleted(k) {
			keys = append(keys, k)
		}
	}
	return appendExtraKeys(keys, v.mut, v.hasBase)
}

func (v *lazyZipGrepHit) unwrapExported(depth int, seen map[exportVisitKey]struct{}) any {
	if v.mut == nil {
		return v.item
	}
	out := make(map[string]any, 3+len(v.mut.extra))
	if !v.mut.isDeleted("entry") {
		out["entry"] = v.item.Entry
	}
	if !v.mut.isDeleted("line") {
		out["line"] = v.item.Line
	}
	if !v.mut.isDeleted("text") {
		out["text"] = v.item.Text
	}
	mergeExtraExported(out, v.mut, depth, seen)
	return out
}

func jsZipGrepHitVal(vm *goja.Runtime, item zipGrepHit) goja.Value {
	return vm.NewDynamicObject(&lazyZipGrepHit{vm: vm, item: item})
}

func jsZipEntryInfoVal(vm *goja.Runtime, item zipEntryInfo) goja.Value {
	return vm.NewDynamicObject(&lazyZipEntryInfo{vm: vm, item: item})
}

func jsReadFnResultVal(vm *goja.Runtime, item readFnResult) goja.Value {
	return vm.NewDynamicObject(&lazyReadFnResult{vm: vm, item: item})
}

// --- lazyJobSummary ---

var jobSummaryBaseKeys = []string{"id", "cmd", "running", "code", "elapsedMs", "bytes"}
var jobSummaryAllKeys = []string{"id", "cmd", "running", "code", "elapsedMs", "bytes", "tail"}

type lazyJobSummary struct {
	vm   *goja.Runtime
	item JobSummary
	mut  *lazyStructMut
}

func (v *lazyJobSummary) exportVisitPtr() uintptr { return uintptr(unsafe.Pointer(v)) }
func (v *lazyJobSummary) isDirty() bool           { return v.mut != nil }

func (v *lazyJobSummary) hasBase(key string) bool {
	switch key {
	case "id", "cmd", "running", "code", "elapsedMs", "bytes":
		return true
	case "tail":
		return v.item.Tail != ""
	}
	return false
}

func (v *lazyJobSummary) Get(key string) goja.Value {
	if v.mut.isDeleted(key) {
		return nil
	}
	if ev, ok := v.mut.getExtra(key); ok {
		return ev
	}
	switch key {
	case "id":
		return v.vm.ToValue(v.item.ID)
	case "cmd":
		return v.vm.ToValue(v.item.Cmd)
	case "running":
		return v.vm.ToValue(v.item.Running)
	case "code":
		return v.vm.ToValue(v.item.Code)
	case "elapsedMs":
		return v.vm.ToValue(v.item.ElapsedMs)
	case "bytes":
		return v.vm.ToValue(v.item.Bytes)
	case "tail":
		if v.item.Tail != "" {
			return v.vm.ToValue(v.item.Tail)
		}
	}
	return nil
}

func (v *lazyJobSummary) Set(key string, val goja.Value) bool {
	return setLazyStructProp(&v.mut, key, val)
}

func (v *lazyJobSummary) Has(key string) bool {
	if v.mut.isDeleted(key) {
		return false
	}
	return v.hasBase(key) || v.mut.hasExtra(key)
}

func (v *lazyJobSummary) Delete(key string) bool {
	return deleteLazyStructProp(&v.mut, key)
}

func (v *lazyJobSummary) Keys() []string {
	if v.mut == nil {
		if v.item.Tail != "" {
			return jobSummaryAllKeys
		}
		return jobSummaryBaseKeys
	}
	keys := make([]string, 0, len(jobSummaryAllKeys)+len(v.mut.extra))
	for _, k := range jobSummaryBaseKeys {
		if !v.mut.isDeleted(k) {
			keys = append(keys, k)
		}
	}
	if v.item.Tail != "" && !v.mut.isDeleted("tail") {
		keys = append(keys, "tail")
	}
	return appendExtraKeys(keys, v.mut, v.hasBase)
}

func (v *lazyJobSummary) unwrapExported(depth int, seen map[exportVisitKey]struct{}) any {
	if v.mut == nil {
		return v.item
	}
	out := make(map[string]any, len(jobSummaryAllKeys)+len(v.mut.extra))
	if !v.mut.isDeleted("id") {
		out["id"] = v.item.ID
	}
	if !v.mut.isDeleted("cmd") {
		out["cmd"] = v.item.Cmd
	}
	if !v.mut.isDeleted("running") {
		out["running"] = v.item.Running
	}
	if !v.mut.isDeleted("code") {
		out["code"] = v.item.Code
	}
	if !v.mut.isDeleted("elapsedMs") {
		out["elapsedMs"] = v.item.ElapsedMs
	}
	if !v.mut.isDeleted("bytes") {
		out["bytes"] = v.item.Bytes
	}
	if v.item.Tail != "" && !v.mut.isDeleted("tail") {
		out["tail"] = v.item.Tail
	}
	mergeExtraExported(out, v.mut, depth, seen)
	return out
}

func jsJobSummaryVal(vm *goja.Runtime, item JobSummary) goja.Value {
	return vm.NewDynamicObject(&lazyJobSummary{vm: vm, item: item})
}

// --- lazySymbolInfo ---

var symbolInfoBaseKeys = []string{"name", "kind", "line", "endLine"}

type lazySymbolInfo struct {
	vm   *goja.Runtime
	item symbolInfo
	mut  *lazyStructMut
}

func (v *lazySymbolInfo) exportVisitPtr() uintptr { return uintptr(unsafe.Pointer(v)) }
func (v *lazySymbolInfo) isDirty() bool           { return v.mut != nil }

func (v *lazySymbolInfo) hasBase(key string) bool {
	switch key {
	case "name", "kind", "line", "endLine":
		return true
	case "receiver":
		return v.item.Receiver != ""
	case "signature":
		return v.item.Signature != ""
	}
	return false
}

func (v *lazySymbolInfo) Get(key string) goja.Value {
	if v.mut.isDeleted(key) {
		return nil
	}
	if ev, ok := v.mut.getExtra(key); ok {
		return ev
	}
	switch key {
	case "name":
		return v.vm.ToValue(v.item.Name)
	case "kind":
		return v.vm.ToValue(v.item.Kind)
	case "receiver":
		if v.item.Receiver != "" {
			return v.vm.ToValue(v.item.Receiver)
		}
	case "signature":
		if v.item.Signature != "" {
			return v.vm.ToValue(v.item.Signature)
		}
	case "line":
		return v.vm.ToValue(v.item.Line)
	case "endLine":
		return v.vm.ToValue(v.item.EndLine)
	}
	return nil
}

func (v *lazySymbolInfo) Set(key string, val goja.Value) bool {
	return setLazyStructProp(&v.mut, key, val)
}

func (v *lazySymbolInfo) Has(key string) bool {
	if v.mut.isDeleted(key) {
		return false
	}
	return v.hasBase(key) || v.mut.hasExtra(key)
}

func (v *lazySymbolInfo) Delete(key string) bool {
	return deleteLazyStructProp(&v.mut, key)
}

func (v *lazySymbolInfo) Keys() []string {
	if v.mut == nil && v.item.Receiver == "" && v.item.Signature == "" {
		return symbolInfoBaseKeys
	}
	extraLen := 0
	if v.mut != nil {
		extraLen = len(v.mut.extra)
	}
	keys := make([]string, 0, 6+extraLen)
	add := func(k string) {
		if !v.mut.isDeleted(k) {
			keys = append(keys, k)
		}
	}
	add("name")
	add("kind")
	if v.item.Receiver != "" {
		add("receiver")
	}
	if v.item.Signature != "" {
		add("signature")
	}
	add("line")
	add("endLine")
	return appendExtraKeys(keys, v.mut, v.hasBase)
}

func (v *lazySymbolInfo) unwrapExported(depth int, seen map[exportVisitKey]struct{}) any {
	if v.mut == nil {
		return v.item
	}
	out := make(map[string]any, 6+len(v.mut.extra))
	if !v.mut.isDeleted("name") {
		out["name"] = v.item.Name
	}
	if !v.mut.isDeleted("kind") {
		out["kind"] = v.item.Kind
	}
	if v.item.Receiver != "" && !v.mut.isDeleted("receiver") {
		out["receiver"] = v.item.Receiver
	}
	if v.item.Signature != "" && !v.mut.isDeleted("signature") {
		out["signature"] = v.item.Signature
	}
	if !v.mut.isDeleted("line") {
		out["line"] = v.item.Line
	}
	if !v.mut.isDeleted("endLine") {
		out["endLine"] = v.item.EndLine
	}
	mergeExtraExported(out, v.mut, depth, seen)
	return out
}

func jsSymbolInfoVal(vm *goja.Runtime, item symbolInfo) goja.Value {
	return vm.NewDynamicObject(&lazySymbolInfo{vm: vm, item: item})
}
