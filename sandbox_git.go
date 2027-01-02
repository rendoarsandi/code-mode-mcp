package main

import (
	"fmt"
	"strings"

	"github.com/dop251/goja"
)

var gitDescriptor = newHostAPIDescriptor(
	hostAPIMethodEntry{"status", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		rejectExtraGitArgs(vm, call, 0, "git.status()")
		sb := getSB()
		out, err := sb.runGit("status", "--short", "--ignore-submodules=all")
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return vm.ToValue(strings.TrimSpace(out))
	}},
	hostAPIMethodEntry{"diff", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		rejectExtraGitArgs(vm, call, 1, "git.diff(statOrOpts?)")
		sb := getSB()
		statOnly := false
		staged := false
		rev := ""
		base := ""
		head := ""
		maxLines := 0
		var paths []string
		if len(call.Arguments) > 0 && !isJSNullish(call.Arguments[0]) {
			arg0 := call.Arguments[0]
			if obj, ok := isJSPlainObject(arg0); ok {
				o := jsOpts{obj}
				o.rejectUnknown(vm, "git.diff(statOrOpts?)", "stat", "staged", "cached", "rev", "ref", "base", "head", "maxLines", "path", "paths")
				if b, ok := o.optBool(vm, "stat", "git.diff(statOrOpts?)"); ok {
					statOnly = b
				}
				if b, ok := o.optBoolAlias(vm, "git.diff(statOrOpts?)", "staged", "cached"); ok {
					staged = b
				}
				if s, ok := o.optStringAlias(vm, "git.diff(statOrOpts?)", "rev", "ref"); ok {
					rev = strings.TrimSpace(s)
				}
				if s, ok := o.optString(vm, "base", "git.diff(statOrOpts?)"); ok {
					base = strings.TrimSpace(s)
				}
				if s, ok := o.optString(vm, "head", "git.diff(statOrOpts?)"); ok {
					head = strings.TrimSpace(s)
				}
				if v, ok := o.optPosInt(vm, "maxLines", "git.diff(statOrOpts?)"); ok {
					maxLines = v
				}
				paths = extractGitPathsOpt(vm, sb.ctx, o, "git.diff")
			} else if b, ok := asJSBool(arg0); ok {
				statOnly = b
			} else {
				panic(vm.NewTypeError(`git.diff(statOrOpts?) expects a boolean or options object (e.g. git.diff({ path: "src/main.go" }), git.diff({ rev: "HEAD~1..HEAD" }), or git.diff(true))`))
			}
		}
		if rev != "" && (base != "" || head != "") {
			panic(vm.NewTypeError("git.diff(statOrOpts?): cannot combine rev/ref with base/head"))
		}
		if head != "" && base == "" {
			panic(vm.NewTypeError("git.diff(statOrOpts?): head option requires base (or use rev)"))
		}
		if staged && base != "" && head != "" {
			panic(vm.NewTypeError("git.diff(statOrOpts?): cannot combine staged/cached with both base and head"))
		}
		args := []string{"diff", "--no-ext-diff", "--no-textconv", "--ignore-submodules=all"}
		if staged {
			args = append(args, "--cached")
		}
		if statOnly {
			args = append(args, "--stat")
		}
		if rev != "" {
			if err := validateGitRef(rev, "git.diff"); err != nil {
				panic(vm.NewGoError(err))
			}
			args = append(args, rev)
			if len(paths) == 0 {
				args = append(args, "--")
			}
		} else if base != "" {
			if err := validateGitRef(base, "git.diff"); err != nil {
				panic(vm.NewGoError(err))
			}
			args = append(args, base)
			if head != "" {
				if err := validateGitRef(head, "git.diff"); err != nil {
					panic(vm.NewGoError(err))
				}
				args = append(args, head)
			}
			if len(paths) == 0 {
				args = append(args, "--")
			}
		}
		return runGitWithPaths(vm, sb, args, paths, maxLines)
	}},
	hostAPIMethodEntry{"log", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return gitLog(vm, getSB(), call)
	}},
	hostAPIMethodEntry{"show", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return gitShow(vm, getSB(), call)
	}},
)

func buildGitAPI(vm *goja.Runtime, getSB func() *sandbox) *goja.Object {
	return newLazyHostAPI(vm, getSB, gitDescriptor)
}

func rejectExtraGitArgs(vm *goja.Runtime, call goja.FunctionCall, maxPos int, sig string) {
	for i := maxPos; i < len(call.Arguments); i++ {
		if !isJSNullish(call.Arguments[i]) {
			panic(vm.NewTypeError(fmt.Sprintf("%s accepts at most %d argument(s), got %d", sig, maxPos, len(call.Arguments))))
		}
	}
}

func gitLog(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	rejectExtraGitArgs(vm, call, 1, "git.log(optsOrN?)")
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

	if len(call.Arguments) > 0 && !isJSNullish(call.Arguments[0]) {
		arg0 := call.Arguments[0]
		if obj, ok := isJSPlainObject(arg0); ok {
			o := jsOpts{obj}
			o.rejectUnknown(vm, "git.log(optsOrN?)", "n", "maxCount", "limit", "count", "max", "stat", "patch", "oneline", "rev", "ref", "grep", "author", "since", "maxLines", "path", "paths")
			if v, ok := o.optPosIntAlias(vm, "git.log(optsOrN?)", "n", "maxCount", "limit", "count", "max"); ok {
				n = v
			}
			if b, ok := o.optBool(vm, "stat", "git.log(optsOrN?)"); ok {
				stat = b
			}
			if b, ok := o.optBool(vm, "patch", "git.log(optsOrN?)"); ok {
				patch = b
			}
			if b, ok := o.optBool(vm, "oneline", "git.log(optsOrN?)"); ok {
				onelineSet = true
				oneline = b
			}
			if s, ok := o.optStringAlias(vm, "git.log(optsOrN?)", "rev", "ref"); ok {
				rev = strings.TrimSpace(s)
			}
			if s, ok := o.optString(vm, "grep", "git.log(optsOrN?)"); ok {
				grepPat = s
			}
			if s, ok := o.optString(vm, "author", "git.log(optsOrN?)"); ok {
				author = s
			}
			if s, ok := o.optString(vm, "since", "git.log(optsOrN?)"); ok {
				since = s
			}
			if v, ok := o.optPosInt(vm, "maxLines", "git.log(optsOrN?)"); ok {
				maxLines = v
			}
			paths = extractGitPathsOpt(vm, sb.ctx, o, "git.log")
		} else if v, ok := asJSPositiveInt(arg0); ok {
			n = v
		} else {
			panic(vm.NewTypeError("git.log(optsOrN?) expects an options object or positive integer"))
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
	const sig = "git.show(rev?, opts?)"
	rejectExtraGitArgs(vm, call, 2, sig)
	rev := "HEAD"
	statSet := false
	stat := false
	patchSet := false
	patch := false
	maxLines := 0
	var paths []string
	var optsObj *goja.Object

	if len(call.Arguments) >= 1 && !isJSNullish(call.Arguments[0]) {
		arg0 := call.Arguments[0]
		if obj, ok := isJSPlainObject(arg0); ok {
			if len(call.Arguments) >= 2 && !isJSNullish(call.Arguments[1]) {
				panic(vm.NewTypeError(sig + ": cannot pass a second argument when first argument is an options object"))
			}
			optsObj = obj
		} else if s, ok := asJSString(arg0); ok {
			if r := strings.TrimSpace(s); r != "" {
				rev = r
			}
			if len(call.Arguments) >= 2 && !isJSNullish(call.Arguments[1]) {
				obj, ok := isJSPlainObject(call.Arguments[1])
				if !ok {
					panic(vm.NewTypeError(sig + ": second argument must be an options object"))
				}
				optsObj = obj
			}
		} else {
			panic(vm.NewTypeError(sig + ": first argument must be a revision string or options object"))
		}
	} else if len(call.Arguments) >= 2 && !isJSNullish(call.Arguments[1]) {
		obj, ok := isJSPlainObject(call.Arguments[1])
		if !ok {
			panic(vm.NewTypeError(sig + ": second argument must be an options object"))
		}
		optsObj = obj
	}
	if optsObj != nil {
		o := jsOpts{optsObj}
		o.rejectUnknown(vm, sig, "rev", "ref", "stat", "patch", "maxLines", "path", "paths")
		if s, ok := o.optStringAlias(vm, sig, "rev", "ref"); ok {
			if r := strings.TrimSpace(s); r != "" {
				rev = r
			}
		}
		if b, ok := o.optBool(vm, "stat", sig); ok {
			statSet = true
			stat = b
		}
		if b, ok := o.optBool(vm, "patch", sig); ok {
			patchSet = true
			patch = b
		}
		if v, ok := o.optPosInt(vm, "maxLines", sig); ok {
			maxLines = v
		}
		paths = extractGitPathsOpt(vm, sb.ctx, o, "git.show")
	}

	if err := validateGitRef(rev, "git.show"); err != nil {
		panic(vm.NewGoError(err))
	}

	// Default unscoped commit inspection to --stat (matching git.log's compact
	// --oneline default) so bare git.show(rev) never dumps a huge multi-file diff.
	// Blob/tree specs (rev:path), file-scoped { path/paths }, and explicit
	// { patch: true } / { stat: false } preserve full output.
	if !statSet && !patchSet && len(paths) == 0 && !strings.Contains(rev, ":") {
		stat = true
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
