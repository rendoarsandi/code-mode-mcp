package main

import "github.com/dop251/goja"

// jsViewExtras stores optional JS property overrides and deletions for DynamicObject struct views.
type jsViewExtras struct {
	extra   map[string]goja.Value
	deleted map[string]bool
}

func (e *jsViewExtras) isDeleted(key string) bool {
	return e.deleted != nil && e.deleted[key]
}

func (e *jsViewExtras) getExtra(key string) (goja.Value, bool) {
	if e.extra == nil {
		return nil, false
	}
	v, ok := e.extra[key]
	return v, ok
}

func (e *jsViewExtras) hasExtra(key string) bool {
	if e.extra == nil {
		return false
	}
	_, ok := e.extra[key]
	return ok
}

func (e *jsViewExtras) Set(key string, val goja.Value) bool {
	if e.deleted != nil {
		delete(e.deleted, key)
	}
	if e.extra == nil {
		e.extra = make(map[string]goja.Value)
	}
	if val == nil {
		val = goja.Undefined()
	}
	e.extra[key] = val
	return true
}

func (e *jsViewExtras) Delete(key string) bool {
	if e.extra != nil {
		delete(e.extra, key)
	}
	if e.deleted == nil {
		e.deleted = make(map[string]bool)
	}
	e.deleted[key] = true
	return true
}

func (e *jsViewExtras) isMutated() bool {
	return len(e.extra) > 0 || len(e.deleted) > 0
}

func (e *jsViewExtras) appendKey(keys []string, key string) []string {
	if !e.isDeleted(key) {
		keys = append(keys, key)
	}
	return keys
}

func (e *jsViewExtras) appendExtraKeys(keys []string, hasStd func(string) bool) []string {
	for k := range e.extra {
		if !hasStd(k) {
			keys = append(keys, k)
		}
	}
	return keys
}

func exportDynamicObjectMap(d goja.DynamicObject, depth int) map[string]any {
	keys := d.Keys()
	out := make(map[string]any, len(keys))
	for _, k := range keys {
		v := d.Get(k)
		if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
			out[k] = nil
		} else {
			out[k] = normalizeExportedResult(v.Export(), depth+1)
		}
	}
	return out
}

// --- grepHit ---

func (h *grepHit) toJS(vm *goja.Runtime) goja.Value {
	return vm.NewDynamicObject(&grepHitView{vm: vm, item: h})
}

type grepHitView struct {
	jsViewExtras
	vm   *goja.Runtime
	item *grepHit
}

func (v *grepHitView) hasStd(key string) bool {
	return key == "file" || key == "line" || key == "text"
}

func (v *grepHitView) Get(key string) goja.Value {
	if v.isDeleted(key) {
		return nil
	}
	if val, ok := v.getExtra(key); ok {
		return val
	}
	switch key {
	case "file":
		return v.vm.ToValue(v.item.File)
	case "line":
		return v.vm.ToValue(v.item.Line)
	case "text":
		return v.vm.ToValue(v.item.Text)
	default:
		return nil
	}
}

func (v *grepHitView) Has(key string) bool {
	if v.isDeleted(key) {
		return false
	}
	return v.hasStd(key) || v.hasExtra(key)
}

func (v *grepHitView) Keys() []string {
	keys := make([]string, 0, 3+len(v.extra))
	keys = v.appendKey(keys, "file")
	keys = v.appendKey(keys, "line")
	keys = v.appendKey(keys, "text")
	return v.appendExtraKeys(keys, v.hasStd)
}

func (v *grepHitView) exportNormalized(depth int) any {
	if !v.isMutated() {
		return *v.item
	}
	return exportDynamicObjectMap(v, depth)
}

// --- grepManyHit ---

func (h *grepManyHit) toJS(vm *goja.Runtime) goja.Value {
	return vm.NewDynamicObject(&grepManyHitView{vm: vm, item: h})
}

type grepManyHitView struct {
	jsViewExtras
	vm   *goja.Runtime
	item *grepManyHit
}

func (v *grepManyHitView) hasStd(key string) bool {
	return key == "file" || key == "line" || key == "text"
}

func (v *grepManyHitView) Get(key string) goja.Value {
	if v.isDeleted(key) {
		return nil
	}
	if val, ok := v.getExtra(key); ok {
		return val
	}
	switch key {
	case "file":
		return v.vm.ToValue(v.item.File)
	case "line":
		return v.vm.ToValue(v.item.Line)
	case "text":
		return v.vm.ToValue(v.item.Text)
	default:
		return nil
	}
}

func (v *grepManyHitView) Has(key string) bool {
	if v.isDeleted(key) {
		return false
	}
	return v.hasStd(key) || v.hasExtra(key)
}

func (v *grepManyHitView) Keys() []string {
	keys := make([]string, 0, 3+len(v.extra))
	keys = v.appendKey(keys, "file")
	keys = v.appendKey(keys, "line")
	keys = v.appendKey(keys, "text")
	return v.appendExtraKeys(keys, v.hasStd)
}

func (v *grepManyHitView) exportNormalized(depth int) any {
	if !v.isMutated() {
		return *v.item
	}
	return exportDynamicObjectMap(v, depth)
}

// --- grepManyResult ---

func (r *grepManyResult) toJS(vm *goja.Runtime) goja.Value {
	return vm.NewDynamicObject(&grepManyResultView{vm: vm, item: r})
}

type grepManyResultView struct {
	jsViewExtras
	vm      *goja.Runtime
	item    *grepManyResult
	hitsVal goja.Value
}

func (v *grepManyResultView) hasStd(key string) bool {
	switch key {
	case "pattern", "count", "hits":
		return true
	case "name":
		return v.item.Name != ""
	case "truncated":
		return v.item.Truncated
	case "skippedLargeFiles":
		return v.item.SkippedLargeFiles != 0
	default:
		return false
	}
}

func (v *grepManyResultView) Get(key string) goja.Value {
	if v.isDeleted(key) {
		return nil
	}
	if val, ok := v.getExtra(key); ok {
		return val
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
			v.hitsVal = toJSArrayWithProps(v.vm, v.item.Hits, nil)
		}
		return v.hitsVal
	}
	return nil
}

func (v *grepManyResultView) Has(key string) bool {
	if v.isDeleted(key) {
		return false
	}
	return v.hasStd(key) || v.hasExtra(key)
}

func (v *grepManyResultView) Keys() []string {
	keys := make([]string, 0, 6+len(v.extra))
	keys = v.appendKey(keys, "pattern")
	if v.item.Name != "" {
		keys = v.appendKey(keys, "name")
	}
	keys = v.appendKey(keys, "count")
	if v.item.Truncated {
		keys = v.appendKey(keys, "truncated")
	}
	if v.item.SkippedLargeFiles != 0 {
		keys = v.appendKey(keys, "skippedLargeFiles")
	}
	keys = v.appendKey(keys, "hits")
	return v.appendExtraKeys(keys, v.hasStd)
}

func (v *grepManyResultView) exportNormalized(depth int) any {
	if !v.isMutated() && v.hitsVal == nil {
		return *v.item
	}
	return exportDynamicObjectMap(v, depth)
}

// --- readManyResult ---

func (r *readManyResult) toJS(vm *goja.Runtime) goja.Value {
	return vm.NewDynamicObject(&readManyResultView{vm: vm, item: r})
}

type readManyResultView struct {
	jsViewExtras
	vm   *goja.Runtime
	item *readManyResult
}

func (v *readManyResultView) hasStd(key string) bool {
	switch key {
	case "path", "exists":
		return true
	case "isDir":
		return v.item.IsDir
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
	default:
		return false
	}
}

func (v *readManyResultView) Get(key string) goja.Value {
	if v.isDeleted(key) {
		return nil
	}
	if val, ok := v.getExtra(key); ok {
		return val
	}
	switch key {
	case "path":
		return v.vm.ToValue(v.item.Path)
	case "exists":
		return v.vm.ToValue(v.item.Exists)
	case "isDir":
		if v.item.IsDir {
			return v.vm.ToValue(true)
		}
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

func (v *readManyResultView) Has(key string) bool {
	if v.isDeleted(key) {
		return false
	}
	return v.hasStd(key) || v.hasExtra(key)
}

func (v *readManyResultView) Keys() []string {
	keys := make([]string, 0, 10+len(v.extra))
	keys = v.appendKey(keys, "path")
	keys = v.appendKey(keys, "exists")
	if v.item.IsDir {
		keys = v.appendKey(keys, "isDir")
	}
	if v.item.Size != 0 {
		keys = v.appendKey(keys, "size")
	}
	if v.item.Lines != 0 {
		keys = v.appendKey(keys, "lines")
	}
	if v.item.StartLine != 0 {
		keys = v.appendKey(keys, "startLine")
	}
	if v.item.EndLine != 0 {
		keys = v.appendKey(keys, "endLine")
	}
	if v.item.Text != "" {
		keys = v.appendKey(keys, "text")
	}
	if v.item.Truncated {
		keys = v.appendKey(keys, "truncated")
	}
	if v.item.Error != "" {
		keys = v.appendKey(keys, "error")
	}
	return v.appendExtraKeys(keys, v.hasStd)
}

func (v *readManyResultView) exportNormalized(depth int) any {
	if !v.isMutated() {
		return *v.item
	}
	return exportDynamicObjectMap(v, depth)
}

// --- grepFnEntry ---

func (e *grepFnEntry) toJS(vm *goja.Runtime) goja.Value {
	return vm.NewDynamicObject(&grepFnEntryView{vm: vm, item: e})
}

type grepFnEntryView struct {
	jsViewExtras
	vm          *goja.Runtime
	item        *grepFnEntry
	hitLinesVal goja.Value
}

func (v *grepFnEntryView) hasStd(key string) bool {
	switch key {
	case "found", "file", "symbol", "startLine", "endLine", "hitLines", "text":
		return true
	case "receiver":
		return v.item.Receiver != ""
	case "signature":
		return v.item.Signature != ""
	case "truncated":
		return v.item.Truncated
	default:
		return false
	}
}

func (v *grepFnEntryView) Get(key string) goja.Value {
	if v.isDeleted(key) {
		return nil
	}
	if val, ok := v.getExtra(key); ok {
		return val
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
			v.hitLinesVal = toJSArrayWithProps(v.vm, v.item.HitLines, nil)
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

func (v *grepFnEntryView) Has(key string) bool {
	if v.isDeleted(key) {
		return false
	}
	return v.hasStd(key) || v.hasExtra(key)
}

func (v *grepFnEntryView) Keys() []string {
	keys := make([]string, 0, 10+len(v.extra))
	keys = v.appendKey(keys, "found")
	keys = v.appendKey(keys, "file")
	keys = v.appendKey(keys, "symbol")
	if v.item.Receiver != "" {
		keys = v.appendKey(keys, "receiver")
	}
	if v.item.Signature != "" {
		keys = v.appendKey(keys, "signature")
	}
	keys = v.appendKey(keys, "startLine")
	keys = v.appendKey(keys, "endLine")
	keys = v.appendKey(keys, "hitLines")
	if v.item.Truncated {
		keys = v.appendKey(keys, "truncated")
	}
	keys = v.appendKey(keys, "text")
	return v.appendExtraKeys(keys, v.hasStd)
}

func (v *grepFnEntryView) exportNormalized(depth int) any {
	if !v.isMutated() && v.hitLinesVal == nil {
		return v.item
	}
	return exportDynamicObjectMap(v, depth)
}

// --- symHit ---

func (h *symHit) toJS(vm *goja.Runtime) goja.Value {
	return vm.NewDynamicObject(&symHitView{vm: vm, item: h})
}

type symHitView struct {
	jsViewExtras
	vm   *goja.Runtime
	item *symHit
}

func (v *symHitView) hasStd(key string) bool {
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
	default:
		return false
	}
}

func (v *symHitView) Get(key string) goja.Value {
	if v.isDeleted(key) {
		return nil
	}
	if val, ok := v.getExtra(key); ok {
		return val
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

func (v *symHitView) Has(key string) bool {
	if v.isDeleted(key) {
		return false
	}
	return v.hasStd(key) || v.hasExtra(key)
}

func (v *symHitView) Keys() []string {
	keys := make([]string, 0, 9+len(v.extra))
	keys = v.appendKey(keys, "file")
	keys = v.appendKey(keys, "name")
	keys = v.appendKey(keys, "kind")
	if v.item.Receiver != "" {
		keys = v.appendKey(keys, "receiver")
	}
	if v.item.Signature != "" {
		keys = v.appendKey(keys, "signature")
	}
	keys = v.appendKey(keys, "line")
	keys = v.appendKey(keys, "endLine")
	if v.item.Truncated {
		keys = v.appendKey(keys, "truncated")
	}
	if v.item.Text != "" {
		keys = v.appendKey(keys, "text")
	}
	return v.appendExtraKeys(keys, v.hasStd)
}

func (v *symHitView) exportNormalized(depth int) any {
	if !v.isMutated() {
		return *v.item
	}
	return exportDynamicObjectMap(v, depth)
}

// --- callerEntry ---

func (e *callerEntry) toJS(vm *goja.Runtime) goja.Value {
	return vm.NewDynamicObject(&callerEntryView{vm: vm, item: e})
}

type callerEntryView struct {
	jsViewExtras
	vm          *goja.Runtime
	item        *callerEntry
	hitLinesVal goja.Value
	snippetsVal goja.Value
}

func (v *callerEntryView) hasStd(key string) bool {
	switch key {
	case "file", "caller", "startLine", "endLine", "hitLines", "snippets":
		return true
	case "receiver":
		return v.item.Receiver != ""
	case "text":
		return v.item.Text != ""
	default:
		return false
	}
}

func (v *callerEntryView) Get(key string) goja.Value {
	if v.isDeleted(key) {
		return nil
	}
	if val, ok := v.getExtra(key); ok {
		return val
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
			v.hitLinesVal = toJSArrayWithProps(v.vm, v.item.HitLines, nil)
		}
		return v.hitLinesVal
	case "snippets":
		if v.snippetsVal == nil {
			v.snippetsVal = toJSArrayWithProps(v.vm, v.item.Snippets, nil)
		}
		return v.snippetsVal
	case "text":
		if v.item.Text != "" {
			return v.vm.ToValue(v.item.Text)
		}
	}
	return nil
}

func (v *callerEntryView) Has(key string) bool {
	if v.isDeleted(key) {
		return false
	}
	return v.hasStd(key) || v.hasExtra(key)
}

func (v *callerEntryView) Keys() []string {
	keys := make([]string, 0, 8+len(v.extra))
	keys = v.appendKey(keys, "file")
	keys = v.appendKey(keys, "caller")
	if v.item.Receiver != "" {
		keys = v.appendKey(keys, "receiver")
	}
	keys = v.appendKey(keys, "startLine")
	keys = v.appendKey(keys, "endLine")
	keys = v.appendKey(keys, "hitLines")
	keys = v.appendKey(keys, "snippets")
	if v.item.Text != "" {
		keys = v.appendKey(keys, "text")
	}
	return v.appendExtraKeys(keys, v.hasStd)
}

func (v *callerEntryView) exportNormalized(depth int) any {
	if !v.isMutated() && v.hitLinesVal == nil && v.snippetsVal == nil {
		return v.item
	}
	return exportDynamicObjectMap(v, depth)
}

// --- readFnResult ---

func (r *readFnResult) toJS(vm *goja.Runtime) goja.Value {
	return vm.NewDynamicObject(&readFnResultView{vm: vm, item: r})
}

type readFnResultView struct {
	jsViewExtras
	vm             *goja.Runtime
	item           *readFnResult
	matchesVal     goja.Value
	suggestionsVal goja.Value
}

func (v *readFnResultView) hasStd(key string) bool {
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
	default:
		return false
	}
}

func (v *readFnResultView) Get(key string) goja.Value {
	if v.isDeleted(key) {
		return nil
	}
	if val, ok := v.getExtra(key); ok {
		return val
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
				v.matchesVal = toJSArrayWithProps(v.vm, v.item.Matches, nil)
			}
			return v.matchesVal
		}
	case "suggestions":
		if len(v.item.Suggestions) > 0 {
			if v.suggestionsVal == nil {
				v.suggestionsVal = toJSArrayWithProps(v.vm, v.item.Suggestions, nil)
			}
			return v.suggestionsVal
		}
	}
	return nil
}

func (v *readFnResultView) Has(key string) bool {
	if v.isDeleted(key) {
		return false
	}
	return v.hasStd(key) || v.hasExtra(key)
}

func (v *readFnResultView) Keys() []string {
	keys := make([]string, 0, 11+len(v.extra))
	keys = v.appendKey(keys, "found")
	keys = v.appendKey(keys, "file")
	keys = v.appendKey(keys, "symbol")
	if v.item.Receiver != "" {
		keys = v.appendKey(keys, "receiver")
	}
	if v.item.Signature != "" {
		keys = v.appendKey(keys, "signature")
	}
	if v.item.StartLine != 0 {
		keys = v.appendKey(keys, "startLine")
	}
	if v.item.EndLine != 0 {
		keys = v.appendKey(keys, "endLine")
	}
	if v.item.Truncated {
		keys = v.appendKey(keys, "truncated")
	}
	if v.item.Text != "" {
		keys = v.appendKey(keys, "text")
	}
	if len(v.item.Matches) > 0 {
		keys = v.appendKey(keys, "matches")
	}
	if len(v.item.Suggestions) > 0 {
		keys = v.appendKey(keys, "suggestions")
	}
	return v.appendExtraKeys(keys, v.hasStd)
}

func (v *readFnResultView) exportNormalized(depth int) any {
	if !v.isMutated() && v.matchesVal == nil && v.suggestionsVal == nil {
		return *v.item
	}
	return exportDynamicObjectMap(v, depth)
}

// --- zipEntryInfo ---

func (e *zipEntryInfo) toJS(vm *goja.Runtime) goja.Value {
	return vm.NewDynamicObject(&zipEntryInfoView{vm: vm, item: e})
}

type zipEntryInfoView struct {
	jsViewExtras
	vm   *goja.Runtime
	item *zipEntryInfo
}

func (v *zipEntryInfoView) hasStd(key string) bool {
	return key == "name" || key == "size" || key == "compressedSize" || key == "isDir"
}

func (v *zipEntryInfoView) Get(key string) goja.Value {
	if v.isDeleted(key) {
		return nil
	}
	if val, ok := v.getExtra(key); ok {
		return val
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
	default:
		return nil
	}
}

func (v *zipEntryInfoView) Has(key string) bool {
	if v.isDeleted(key) {
		return false
	}
	return v.hasStd(key) || v.hasExtra(key)
}

func (v *zipEntryInfoView) Keys() []string {
	keys := make([]string, 0, 4+len(v.extra))
	keys = v.appendKey(keys, "name")
	keys = v.appendKey(keys, "size")
	keys = v.appendKey(keys, "compressedSize")
	keys = v.appendKey(keys, "isDir")
	return v.appendExtraKeys(keys, v.hasStd)
}

func (v *zipEntryInfoView) exportNormalized(depth int) any {
	if !v.isMutated() {
		return *v.item
	}
	return exportDynamicObjectMap(v, depth)
}

// --- zipGrepHit ---

func (h *zipGrepHit) toJS(vm *goja.Runtime) goja.Value {
	return vm.NewDynamicObject(&zipGrepHitView{vm: vm, item: h})
}

type zipGrepHitView struct {
	jsViewExtras
	vm   *goja.Runtime
	item *zipGrepHit
}

func (v *zipGrepHitView) hasStd(key string) bool {
	return key == "entry" || key == "line" || key == "text"
}

func (v *zipGrepHitView) Get(key string) goja.Value {
	if v.isDeleted(key) {
		return nil
	}
	if val, ok := v.getExtra(key); ok {
		return val
	}
	switch key {
	case "entry":
		return v.vm.ToValue(v.item.Entry)
	case "line":
		return v.vm.ToValue(v.item.Line)
	case "text":
		return v.vm.ToValue(v.item.Text)
	default:
		return nil
	}
}

func (v *zipGrepHitView) Has(key string) bool {
	if v.isDeleted(key) {
		return false
	}
	return v.hasStd(key) || v.hasExtra(key)
}

func (v *zipGrepHitView) Keys() []string {
	keys := make([]string, 0, 3+len(v.extra))
	keys = v.appendKey(keys, "entry")
	keys = v.appendKey(keys, "line")
	keys = v.appendKey(keys, "text")
	return v.appendExtraKeys(keys, v.hasStd)
}

func (v *zipGrepHitView) exportNormalized(depth int) any {
	if !v.isMutated() {
		return *v.item
	}
	return exportDynamicObjectMap(v, depth)
}
