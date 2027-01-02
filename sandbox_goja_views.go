package main

import "github.com/dop251/goja"

func setProp(obj *goja.Object, k string, v any) {
	_ = obj.Set(k, v)
}

func jsGrepHitVal(vm *goja.Runtime, item grepHit) goja.Value {
	obj := vm.NewObject()
	setProp(obj, "file", item.File)
	setProp(obj, "line", item.Line)
	setProp(obj, "text", item.Text)
	return obj
}

func jsGrepManyHitVal(vm *goja.Runtime, item grepManyHit) goja.Value {
	obj := vm.NewObject()
	setProp(obj, "file", item.File)
	setProp(obj, "line", item.Line)
	setProp(obj, "text", item.Text)
	return obj
}

func jsGrepManyResultVal(vm *goja.Runtime, item grepManyResult) goja.Value {
	obj := vm.NewObject()
	setProp(obj, "pattern", item.Pattern)
	if item.Name != "" {
		setProp(obj, "name", item.Name)
	}
	setProp(obj, "count", item.Count)
	if item.Truncated {
		setProp(obj, "truncated", true)
	}
	if item.SkippedLargeFiles != 0 {
		setProp(obj, "skippedLargeFiles", item.SkippedLargeFiles)
	}
	setProp(obj, "hits", buildTypedJSArray(vm, item.Hits))
	return obj
}

func jsSymHitVal(vm *goja.Runtime, item symHit) goja.Value {
	obj := vm.NewObject()
	setProp(obj, "file", item.File)
	setProp(obj, "name", item.Name)
	setProp(obj, "kind", item.Kind)
	if item.Receiver != "" {
		setProp(obj, "receiver", item.Receiver)
	}
	if item.Signature != "" {
		setProp(obj, "signature", item.Signature)
	}
	setProp(obj, "line", item.Line)
	setProp(obj, "endLine", item.EndLine)
	if item.Truncated {
		setProp(obj, "truncated", true)
	}
	if item.Text != "" {
		setProp(obj, "text", item.Text)
	}
	return obj
}

func jsSymbolInfoVal(vm *goja.Runtime, item symbolInfo) goja.Value {
	obj := vm.NewObject()
	setProp(obj, "name", item.Name)
	setProp(obj, "kind", item.Kind)
	if item.Receiver != "" {
		setProp(obj, "receiver", item.Receiver)
	}
	if item.Signature != "" {
		setProp(obj, "signature", item.Signature)
	}
	setProp(obj, "line", item.Line)
	setProp(obj, "endLine", item.EndLine)
	return obj
}

func jsCallerEntryVal(vm *goja.Runtime, item *callerEntry) goja.Value {
	if item == nil {
		return goja.Null()
	}
	obj := vm.NewObject()
	setProp(obj, "file", item.File)
	setProp(obj, "caller", item.Caller)
	if item.Receiver != "" {
		setProp(obj, "receiver", item.Receiver)
	}
	setProp(obj, "startLine", item.StartLine)
	setProp(obj, "endLine", item.EndLine)
	setProp(obj, "hitLines", buildTypedJSArray(vm, item.HitLines))
	setProp(obj, "snippets", buildTypedJSArray(vm, item.Snippets))
	if item.Text != "" {
		setProp(obj, "text", item.Text)
	}
	return obj
}

func jsGrepFnEntryVal(vm *goja.Runtime, item *grepFnEntry) goja.Value {
	if item == nil {
		return goja.Null()
	}
	obj := vm.NewObject()
	setProp(obj, "found", item.Found)
	setProp(obj, "file", item.File)
	setProp(obj, "symbol", item.Symbol)
	if item.Receiver != "" {
		setProp(obj, "receiver", item.Receiver)
	}
	if item.Signature != "" {
		setProp(obj, "signature", item.Signature)
	}
	setProp(obj, "startLine", item.StartLine)
	setProp(obj, "endLine", item.EndLine)
	setProp(obj, "hitLines", buildTypedJSArray(vm, item.HitLines))
	if item.Truncated {
		setProp(obj, "truncated", true)
	}
	setProp(obj, "text", item.Text)
	return obj
}

func jsReadManyResultVal(vm *goja.Runtime, item readManyResult) goja.Value {
	obj := vm.NewObject()
	setProp(obj, "path", item.Path)
	setProp(obj, "exists", item.Exists)
	if item.Size != 0 {
		setProp(obj, "size", item.Size)
	}
	if item.Lines != 0 {
		setProp(obj, "lines", item.Lines)
	}
	if item.StartLine != 0 {
		setProp(obj, "startLine", item.StartLine)
	}
	if item.EndLine != 0 {
		setProp(obj, "endLine", item.EndLine)
	}
	if item.Text != "" {
		setProp(obj, "text", item.Text)
	}
	if item.Truncated {
		setProp(obj, "truncated", true)
	}
	if item.Error != "" {
		setProp(obj, "error", item.Error)
	}
	return obj
}

func jsZipEntryInfoVal(vm *goja.Runtime, item zipEntryInfo) goja.Value {
	obj := vm.NewObject()
	setProp(obj, "name", item.Name)
	setProp(obj, "size", item.Size)
	setProp(obj, "compressedSize", item.CompressedSize)
	setProp(obj, "isDir", item.IsDir)
	return obj
}

func jsZipGrepHitVal(vm *goja.Runtime, item zipGrepHit) goja.Value {
	obj := vm.NewObject()
	setProp(obj, "entry", item.Entry)
	setProp(obj, "line", item.Line)
	setProp(obj, "text", item.Text)
	return obj
}

func jsReadFnResultVal(vm *goja.Runtime, item readFnResult) goja.Value {
	obj := vm.NewObject()
	setProp(obj, "found", item.Found)
	setProp(obj, "file", item.File)
	setProp(obj, "symbol", item.Symbol)
	if item.Receiver != "" {
		setProp(obj, "receiver", item.Receiver)
	}
	if item.Signature != "" {
		setProp(obj, "signature", item.Signature)
	}
	if item.StartLine != 0 {
		setProp(obj, "startLine", item.StartLine)
	}
	if item.EndLine != 0 {
		setProp(obj, "endLine", item.EndLine)
	}
	if item.Truncated {
		setProp(obj, "truncated", true)
	}
	if item.Text != "" {
		setProp(obj, "text", item.Text)
	}
	if len(item.Matches) > 0 {
		setProp(obj, "matches", buildTypedJSArray(vm, item.Matches))
	}
	if len(item.Suggestions) > 0 {
		setProp(obj, "suggestions", buildTypedJSArray(vm, item.Suggestions))
	}
	return obj
}

func jsJobSummaryVal(vm *goja.Runtime, item JobSummary) goja.Value {
	obj := vm.NewObject()
	setProp(obj, "id", item.ID)
	setProp(obj, "cmd", item.Cmd)
	setProp(obj, "running", item.Running)
	setProp(obj, "code", item.Code)
	setProp(obj, "elapsedMs", item.ElapsedMs)
	setProp(obj, "bytes", item.Bytes)
	if item.Tail != "" {
		setProp(obj, "tail", item.Tail)
	}
	return obj
}
