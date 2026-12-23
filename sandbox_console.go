package main

import (
	"strings"

	"github.com/dop251/goja"
)

func bindConsoleAPIs(vm *goja.Runtime, getSB func() *sandbox) {
	// print / log / preview / console (with scratch ring buffer) / out budget helper
	printFn := func(call goja.FunctionCall) goja.Value {
		sb := getSB()
		parts := make([]string, len(call.Arguments))
		for i, a := range call.Arguments {
			parts[i] = formatJSVal(a)
		}
		line := strings.Join(parts, " ")
		sb.out.WriteString(line + "\n")
		sb.scratch.Write(line)
		return goja.Undefined()
	}
	debugFn := func(call goja.FunctionCall) goja.Value {
		sb := getSB()
		parts := make([]string, len(call.Arguments))
		for i, a := range call.Arguments {
			parts[i] = formatJSVal(a)
		}
		sb.scratch.Write(strings.Join(parts, " "))
		return goja.Undefined()
	}
	printVal := vm.ToValue(printFn)
	debugVal := vm.ToValue(debugFn)
	_ = vm.Set("print", printVal)
	_ = vm.Set("log", printVal)
	_ = vm.Set("preview", func(call goja.FunctionCall) goja.Value {
		_ = getSB()
		if len(call.Arguments) == 0 {
			return vm.ToValue("")
		}
		maxChars := 200
		if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
			maxChars = int(call.Arguments[1].ToInteger())
		}
		return vm.ToValue(previewJSVal(call.Arguments[0], maxChars))
	})
	_ = vm.Set("console", newHostAPIObject(vm,
		hostAPIMethod{"log", printVal},
		hostAPIMethod{"info", printVal},
		hostAPIMethod{"warn", printVal},
		hostAPIMethod{"error", printVal},
		hostAPIMethod{"debug", debugVal},
		hostAPIMethod{"tail", func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			n := 20
			if len(call.Arguments) >= 1 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
				n = int(call.Arguments[0].ToInteger())
			}
			return vm.ToValue(sb.scratch.Tail(n))
		}},
		hostAPIMethod{"buffer", func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			return vm.ToValue(sb.scratch.Buffer())
		}},
		hostAPIMethod{"dropped", func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			return vm.ToValue(sb.scratch.Dropped())
		}},
		hostAPIMethod{"clear", func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			sb.scratch.Clear()
			return goja.Undefined()
		}},
	))
	_ = vm.Set("out", newHostAPIObject(vm,
		hostAPIMethod{"limit", func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			return vm.ToValue(sb.out.limit)
		}},
		hostAPIMethod{"used", func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			return vm.ToValue(sb.out.TotalBytes())
		}},
		hostAPIMethod{"remaining", func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			rem := max(sb.out.limit-sb.out.TotalBytes(), 0)
			return vm.ToValue(rem)
		}},
		hostAPIMethod{"truncated", func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			return vm.ToValue(sb.out.TotalBytes() > sb.out.limit)
		}},
	))
}
