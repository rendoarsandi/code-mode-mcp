package main

import (
	"fmt"
	"strings"

	"github.com/dop251/goja"
)

func buildGitAPI(vm *goja.Runtime, getSB func() *sandbox) map[string]any {
	return map[string]any{
		"status": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			out, err := sb.runGit("status", "--short", "--ignore-submodules=all")
			if err != nil {
				panic(vm.NewGoError(err))
			}
			return vm.ToValue(strings.TrimSpace(out))
		},
		"diff": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			statOnly := false
			staged := false
			maxLines := 0
			var paths []string
			if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
				arg0 := call.Arguments[0]
				if obj, ok := arg0.(*goja.Object); ok && obj.ClassName() != "RegExp" {
					if sv := obj.Get("stat"); sv != nil && !goja.IsUndefined(sv) && !goja.IsNull(sv) {
						statOnly = sv.ToBoolean()
					}
					if cv := obj.Get("staged"); cv != nil && !goja.IsUndefined(cv) && !goja.IsNull(cv) {
						staged = cv.ToBoolean()
					} else if cv := obj.Get("cached"); cv != nil && !goja.IsUndefined(cv) && !goja.IsNull(cv) {
						staged = cv.ToBoolean()
					}
					if mv := obj.Get("maxLines"); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
						if n := int(mv.ToInteger()); n > 0 {
							maxLines = n
						}
					}
					paths = extractGitPathsOpt(vm, sb.ctx, obj, "git.diff")
				} else {
					statOnly = arg0.ToBoolean()
				}
			}
			args := []string{"diff", "--no-ext-diff", "--no-textconv", "--ignore-submodules=all"}
			if staged {
				args = append(args, "--cached")
			}
			if statOnly {
				args = append(args, "--stat")
			}
			return runGitWithPaths(vm, sb, args, paths, maxLines)
		},
		"log": func(call goja.FunctionCall) goja.Value {
			return gitLog(vm, getSB(), call)
		},
		"show": func(call goja.FunctionCall) goja.Value {
			return gitShow(vm, getSB(), call)
		},
	}
}

func gitLog(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	n := 10
	stat := false
	patch := false
	onelineSet := false
	oneline := false
	rev := ""
	grepPat := ""
	author := ""
	since := ""
	maxLines := 0
	var paths []string

	if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
		arg0 := call.Arguments[0]
		if obj, ok := arg0.(*goja.Object); ok {
			if obj.ClassName() != "RegExp" {
				if nv := obj.Get("n"); nv != nil && !goja.IsUndefined(nv) && !goja.IsNull(nv) {
					if v := int(nv.ToInteger()); v > 0 {
						n = v
					}
				}
				if sv := obj.Get("stat"); sv != nil && !goja.IsUndefined(sv) && !goja.IsNull(sv) {
					stat = sv.ToBoolean()
				}
				if pv := obj.Get("patch"); pv != nil && !goja.IsUndefined(pv) && !goja.IsNull(pv) {
					patch = pv.ToBoolean()
				}
				if ov := obj.Get("oneline"); ov != nil && !goja.IsUndefined(ov) && !goja.IsNull(ov) {
					onelineSet = true
					oneline = ov.ToBoolean()
				}
				if rv := obj.Get("rev"); rv != nil && !goja.IsUndefined(rv) && !goja.IsNull(rv) {
					rev = strings.TrimSpace(rv.String())
				} else if rv := obj.Get("ref"); rv != nil && !goja.IsUndefined(rv) && !goja.IsNull(rv) {
					rev = strings.TrimSpace(rv.String())
				}
				if gv := obj.Get("grep"); gv != nil && !goja.IsUndefined(gv) && !goja.IsNull(gv) {
					grepPat = gv.String()
				}
				if av := obj.Get("author"); av != nil && !goja.IsUndefined(av) && !goja.IsNull(av) {
					author = av.String()
				}
				if sv := obj.Get("since"); sv != nil && !goja.IsUndefined(sv) && !goja.IsNull(sv) {
					since = sv.String()
				}
				if mv := obj.Get("maxLines"); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
					if v := int(mv.ToInteger()); v > 0 {
						maxLines = v
					}
				}
				paths = extractGitPathsOpt(vm, sb.ctx, obj, "git.log")
			} else {
				panic(vm.NewTypeError("git.log(optsOrN?) expects an options object or positive integer"))
			}
		} else {
			switch arg0.Export().(type) {
			case int64, float64, int:
				if v := int(arg0.ToInteger()); v > 0 {
					n = v
				}
			default:
				panic(vm.NewTypeError("git.log(optsOrN?) expects an options object or positive integer"))
			}
		}
	}
	if n < 1 {
		n = 1
	}
	if n > 500 {
		n = 500
	}
	if !onelineSet {
		oneline = !stat && !patch
	}

	args := []string{"log", "--no-ext-diff", "--no-textconv", fmt.Sprintf("-n%d", n)}
	if oneline {
		args = append(args, "--oneline")
	}
	if stat {
		args = append(args, "--stat")
	}
	if patch {
		args = append(args, "-p")
	}
	if grepPat != "" {
		args = append(args, "--grep="+grepPat)
	}
	if author != "" {
		args = append(args, "--author="+author)
	}
	if since != "" {
		args = append(args, "--since="+since)
	}
	if rev != "" {
		if err := validateGitRef(rev, "git.log"); err != nil {
			panic(vm.NewGoError(err))
		}
		args = append(args, rev)
	}
	return runGitWithPaths(vm, sb, args, paths, maxLines)
}

func gitShow(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	rev := "HEAD"
	stat := false
	patchSet := false
	patch := false
	maxLines := 0
	var paths []string
	var optsVal goja.Value

	if len(call.Arguments) >= 1 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
		arg0 := call.Arguments[0]
		if obj, ok := arg0.(*goja.Object); ok && obj.ClassName() != "RegExp" {
			optsVal = arg0
		} else {
			r := strings.TrimSpace(arg0.String())
			if r != "" {
				rev = r
			}
			if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
				optsVal = call.Arguments[1]
			}
		}
	}
	if optsVal != nil {
		if obj, ok := optsVal.(*goja.Object); ok && obj.ClassName() != "RegExp" {
			if sv := obj.Get("stat"); sv != nil && !goja.IsUndefined(sv) && !goja.IsNull(sv) {
				stat = sv.ToBoolean()
			}
			if pv := obj.Get("patch"); pv != nil && !goja.IsUndefined(pv) && !goja.IsNull(pv) {
				patchSet = true
				patch = pv.ToBoolean()
			}
			if mv := obj.Get("maxLines"); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
				if v := int(mv.ToInteger()); v > 0 {
					maxLines = v
				}
			}
			paths = extractGitPathsOpt(vm, sb.ctx, obj, "git.show")
		}
	}

	if err := validateGitRef(rev, "git.show"); err != nil {
		panic(vm.NewGoError(err))
	}

	args := []string{"show", "--no-ext-diff", "--no-textconv"}
	if stat {
		args = append(args, "--stat")
		if patchSet && patch {
			args = append(args, "-p")
		}
	} else if patchSet && !patch {
		args = append(args, "--no-patch")
	}
	args = append(args, rev)
	return runGitWithPaths(vm, sb, args, paths, maxLines)
}
