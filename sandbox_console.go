package main

import (
	"github.com/dop251/goja"
)

var consoleDescriptor = newHostAPIDescriptor(
	hostAPIMethodEntry{"log", nil},
	hostAPIMethodEntry{"info", nil},
	hostAPIMethodEntry{"warn", nil},
	hostAPIMethodEntry{"error", nil},
	hostAPIMethodEntry{"debug", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		writeConsoleArgs(vm, getSB(), call.Arguments, false)
		return goja.Undefined()
	}},
	hostAPIMethodEntry{"tail", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		sb := getSB()
		n := 20
		if len(call.Arguments) >= 1 {
			if parsed, ok := optJSPosInt(vm, call.Arguments[0], "console.tail(n?)", "n"); ok {
				n = parsed
			}
		}
		return vm.ToValue(sb.scratch.Tail(n))
	}},
	hostAPIMethodEntry{"buffer", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		sb := getSB()
		return vm.ToValue(sb.scratch.Buffer())
	}},
	hostAPIMethodEntry{"dropped", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		sb := getSB()
		return vm.ToValue(sb.scratch.Dropped())
	}},
	hostAPIMethodEntry{"clear", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		sb := getSB()
		sb.scratch.Clear()
		return goja.Undefined()
	}},
)

var outDescriptor = newHostAPIDescriptor(
	hostAPIMethodEntry{"limit", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		sb := getSB()
		return vm.ToValue(sb.out.limit)
	}},
	hostAPIMethodEntry{"used", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		sb := getSB()
		return vm.ToValue(sb.out.TotalBytes())
	}},
	hostAPIMethodEntry{"remaining", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		sb := getSB()
		rem := max(sb.out.limit-sb.out.TotalBytes(), 0)
		return vm.ToValue(rem)
	}},
	hostAPIMethodEntry{"truncated", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		sb := getSB()
		return vm.ToValue(sb.out.TotalBytes() > sb.out.limit)
	}},
)

func writeConsoleArgs(vm *goja.Runtime, sb *sandbox, args []goja.Value, toOut bool) {
	stream := sb.scratch.newLineStream()
	for i, a := range args {
		if sb.ctx != nil && i&31 == 0 && sb.ctx.Err() != nil {
			panic(vm.NewGoError(sb.ctx.Err()))
		}
		part, err := formatJSValCompactBounded(a, sb.ctx, maxConsoleFormatBytes)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		if i > 0 {
			if toOut {
				sb.out.WriteString(" ")
			}
			stream.WriteChunk(" ")
		}
		if toOut {
			sb.out.WriteString(part)
		}
		stream.WriteChunk(part)
	}
	if toOut {
		sb.out.WriteString("\n")
	}
	stream.Flush()
}

func bindConsoleAPIs(vm *goja.Runtime, getSB func() *sandbox) {
	// print / log / preview / console (with scratch ring buffer) / out budget helper
	printVal := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		writeConsoleArgs(vm, getSB(), call.Arguments, true)
		return goja.Undefined()
	})
	_ = vm.Set("print", printVal)
	_ = vm.Set("log", printVal)
	_ = vm.Set("preview", func(call goja.FunctionCall) goja.Value {
		_ = getSB()
		if len(call.Arguments) == 0 {
			return vm.ToValue("")
		}
		maxChars := 200
		if len(call.Arguments) >= 2 {
			if parsed, ok := optJSPosInt(vm, call.Arguments[1], "preview(val, maxChars?)", "maxChars"); ok {
				maxChars = parsed
			}
		}
		return vm.ToValue(previewJSVal(call.Arguments[0], maxChars))
	})
	_ = vm.Set("console", newLazyHostAPIWithShared(vm, getSB, consoleDescriptor, printVal))
	_ = vm.Set("out", newLazyHostAPI(vm, getSB, outDescriptor))
}
