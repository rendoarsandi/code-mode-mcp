package main

import (
	"slices"

	"github.com/dop251/goja"
)

// hostAPIMethodFn is the uniform Go handler signature for lazily wrapped host API methods.
type hostAPIMethodFn func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value

type hostAPIMethodEntry struct {
	name string
	fn   hostAPIMethodFn // nil means resolve to lazyHostAPI.sharedVal
}

// hostAPIDescriptor is an immutable, package-level method table for a host API namespace.
type hostAPIDescriptor struct {
	names   []string
	methods map[string]hostAPIMethodFn
}

func newHostAPIDescriptor(entries ...hostAPIMethodEntry) *hostAPIDescriptor {
	names := make([]string, len(entries))
	methods := make(map[string]hostAPIMethodFn, len(entries))
	for i, e := range entries {
		names[i] = e.name
		methods[e.name] = e.fn
	}
	return &hostAPIDescriptor{
		names:   names,
		methods: methods,
	}
}

func extendHostAPIDescriptor(base *hostAPIDescriptor, extra ...hostAPIMethodEntry) *hostAPIDescriptor {
	names := make([]string, 0, len(base.names)+len(extra))
	names = append(names, base.names...)
	methods := make(map[string]hostAPIMethodFn, len(base.methods)+len(extra))
	for k, v := range base.methods {
		methods[k] = v
	}
	for _, e := range extra {
		if _, exists := methods[e.name]; !exists {
			names = append(names, e.name)
		}
		methods[e.name] = e.fn
	}
	return &hostAPIDescriptor{
		names:   names,
		methods: methods,
	}
}

// lazyHostAPI implements goja.DynamicObject for host API namespaces (fs, git, zip, console,
// out, session, sh, net), wrapping each method via vm.ToValue only on its first Get lookup
// and caching the resulting goja.Value for the lifetime of the namespace instance.
type lazyHostAPI struct {
	vm            *goja.Runtime
	getSB         func() *sandbox
	desc          *hostAPIDescriptor
	sharedVal     goja.Value
	cache         map[string]goja.Value
	overrides     map[string]goja.Value
	overrideOrder []string
	deleted       map[string]bool
}

func newLazyHostAPI(vm *goja.Runtime, getSB func() *sandbox, desc *hostAPIDescriptor) *goja.Object {
	return vm.NewDynamicObject(&lazyHostAPI{
		vm:    vm,
		getSB: getSB,
		desc:  desc,
	})
}

func newLazyHostAPIWithShared(vm *goja.Runtime, getSB func() *sandbox, desc *hostAPIDescriptor, sharedVal goja.Value) *goja.Object {
	return vm.NewDynamicObject(&lazyHostAPI{
		vm:        vm,
		getSB:     getSB,
		desc:      desc,
		sharedVal: sharedVal,
	})
}

func newLazyHostAPIPair(vm *goja.Runtime, getSB func() *sandbox, desc *hostAPIDescriptor) (*goja.Object, *lazyHostAPI) {
	h := &lazyHostAPI{
		vm:    vm,
		getSB: getSB,
		desc:  desc,
	}
	return vm.NewDynamicObject(h), h
}

func (h *lazyHostAPI) getNative(key string) goja.Value {
	if h.cache != nil {
		if v, ok := h.cache[key]; ok {
			return v
		}
	}
	fn, ok := h.desc.methods[key]
	if !ok {
		return nil
	}
	if fn == nil {
		return h.sharedVal
	}
	vm := h.vm
	getSB := h.getSB
	val := vm.ToValue(func(call goja.FunctionCall) goja.Value {
		return fn(vm, getSB, call)
	})
	if h.cache == nil {
		h.cache = make(map[string]goja.Value, 4)
	}
	h.cache[key] = val
	return val
}

func (h *lazyHostAPI) Get(key string) goja.Value {
	if h.deleted != nil && h.deleted[key] {
		return nil
	}
	if h.overrides != nil {
		if v, ok := h.overrides[key]; ok {
			return v
		}
	}
	return h.getNative(key)
}

func (h *lazyHostAPI) Set(key string, val goja.Value) bool {
	if val == nil {
		val = goja.Undefined()
	}
	if h.deleted != nil {
		delete(h.deleted, key)
	}
	if h.overrides == nil {
		h.overrides = make(map[string]goja.Value, 2)
	}
	if _, isStd := h.desc.methods[key]; !isStd {
		if _, existed := h.overrides[key]; !existed {
			h.overrideOrder = append(h.overrideOrder, key)
		}
	}
	h.overrides[key] = val
	return true
}

func (h *lazyHostAPI) Has(key string) bool {
	if h.deleted != nil && h.deleted[key] {
		return false
	}
	if h.overrides != nil {
		if _, ok := h.overrides[key]; ok {
			return true
		}
	}
	_, ok := h.desc.methods[key]
	return ok
}

func (h *lazyHostAPI) Delete(key string) bool {
	if h.overrides != nil {
		if _, existed := h.overrides[key]; existed {
			delete(h.overrides, key)
			if len(h.overrideOrder) > 0 {
				h.overrideOrder = slices.DeleteFunc(h.overrideOrder, func(k string) bool { return k == key })
			}
		}
	}
	if _, isStd := h.desc.methods[key]; isStd {
		if h.deleted == nil {
			h.deleted = make(map[string]bool, 2)
		}
		h.deleted[key] = true
	}
	return true
}

func (h *lazyHostAPI) Keys() []string {
	if len(h.deleted) == 0 && len(h.overrideOrder) == 0 {
		out := make([]string, len(h.desc.names))
		copy(out, h.desc.names)
		return out
	}
	keys := make([]string, 0, len(h.desc.names)+len(h.overrideOrder))
	for _, k := range h.desc.names {
		if h.deleted != nil && h.deleted[k] {
			continue
		}
		keys = append(keys, k)
	}
	keys = append(keys, h.overrideOrder...)
	return keys
}
