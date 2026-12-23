package main

import (
	"fmt"
	"strings"

	"github.com/dop251/goja"
)

func buildGitAPI(vm *goja.Runtime, getSB func() *sandbox) *goja.Object {
	return newHostAPIObject(vm,
		hostAPIMethod{"status", func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			out, err := sb.runGit("status", "--short", "--ignore-submodules=all")
			if err != nil {
				panic(vm.NewGoError(err))
			}
			return vm.ToValue(strings.TrimSpace(out))
		}},
		hostAPIMethod{"diff", func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			statOnly := false
			staged := false
			maxLines := 0
			var paths []string
			if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
				arg0 := call.Arguments[0]
				if obj, ok := arg0.(*goja.Object); ok && obj.ClassName() != "RegExp" {
					o := jsOpts{obj}
					if b, ok := o.optBool("stat"); ok {
						statOnly = b
					}
					if b, ok := o.optBool("staged"); ok {
						staged = b
					} else if b, ok := o.optBool("cached"); ok {
						staged = b
					}
					if v, ok := o.optPosInt("maxLines"); ok {
						maxLines = v
					}
					paths = extractGitPathsOpt(vm, sb.ctx, o, "git.diff")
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
		}},
		hostAPIMethod{"log", func(call goja.FunctionCall) goja.Value {
			return gitLog(vm, getSB(), call)
		}},
		hostAPIMethod{"show", func(call goja.FunctionCall) goja.Value {
			return gitShow(vm, getSB(), call)
		}},
	)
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
				o := jsOpts{obj}
				if v, ok := o.optPosInt("n"); ok {
					n = v
				}
				if b, ok := o.optBool("stat"); ok {
					stat = b
				}
				if b, ok := o.optBool("patch"); ok {
					patch = b
				}
				if b, ok := o.optBool("oneline"); ok {
					onelineSet = true
					oneline = b
				}
				if s, ok := o.optString("rev"); ok {
					rev = strings.TrimSpace(s)
				} else if s, ok := o.optString("ref"); ok {
					rev = strings.TrimSpace(s)
				}
				if s, ok := o.optString("grep"); ok {
					grepPat = s
				}
				if s, ok := o.optString("author"); ok {
					author = s
				}
				if s, ok := o.optString("since"); ok {
					since = s
				}
				if v, ok := o.optPosInt("maxLines"); ok {
					maxLines = v
				}
				paths = extractGitPathsOpt(vm, sb.ctx, o, "git.log")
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
	n = min(max(n, 1), 500)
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
			o := jsOpts{obj}
			if b, ok := o.optBool("stat"); ok {
				stat = b
			}
			if b, ok := o.optBool("patch"); ok {
				patchSet = true
				patch = b
			}
			if v, ok := o.optPosInt("maxLines"); ok {
				maxLines = v
			}
			paths = extractGitPathsOpt(vm, sb.ctx, o, "git.show")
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
