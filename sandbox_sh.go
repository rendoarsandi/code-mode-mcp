package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dop251/goja"
)

func bindShellAPIs(vm *goja.Runtime, getSB func() *sandbox, readOnly bool, allowShell bool) goja.Value {
	// sh API (omitted entirely in read-only code_read mode)
	if readOnly {
		_ = vm.Set("sh", goja.Undefined())
		_ = vm.Set("$", goja.Undefined())
		return nil
	}

	dollarFn := func(call goja.FunctionCall) goja.Value {
		sb := requireShellAccess(vm, getSB, "sh.$")
		cmdStr := buildShellTemplateCommand(vm, sb.ctx, call)
		return runShellWithOpts(vm, sb, cmdStr, nil)
	}
	dollarVal := vm.ToValue(dollarFn)
	if allowShell {
		_ = vm.Set("$", dollarVal)
	} else {
		_ = vm.Set("$", goja.Undefined())
	}

	_ = vm.Set("sh", newHostAPIObject(vm,
		hostAPIMethod{"$", dollarVal},
		hostAPIMethod{"quote", func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			if len(call.Arguments) == 0 {
				return vm.ToValue("''")
			}
			return vm.ToValue(shQuoteJSValue(vm, sb.ctx, call.Arguments[0]))
		}},
		hostAPIMethod{"tmpDir", func(call goja.FunctionCall) goja.Value {
			sb := requireShellAccess(vm, getSB, "sh.tmpDir")
			dir, err := sb.ensureTmpDir()
			if err != nil {
				panic(vm.NewGoError(err))
			}
			return vm.ToValue(dir)
		}},
		hostAPIMethod{"tmpFile", func(call goja.FunctionCall) goja.Value {
			return shTmpFile(vm, requireShellAccess(vm, getSB, "sh.tmpFile"), call)
		}},
		hostAPIMethod{"run", func(call goja.FunctionCall) goja.Value {
			sb := requireShellAccess(vm, getSB, "sh.run")
			if len(call.Arguments) < 1 {
				panic(vm.NewTypeError("sh.run(command, opts?) requires command"))
			}
			var optsVal goja.Value
			if len(call.Arguments) >= 2 {
				optsVal = call.Arguments[1]
			}
			return runShellWithOpts(vm, sb, call.Arguments[0].String(), optsVal)
		}},
		hostAPIMethod{"check", func(call goja.FunctionCall) goja.Value {
			return shCheck(vm, requireShellAccess(vm, getSB, "sh.check"), call)
		}},
		hostAPIMethod{"parallel", func(call goja.FunctionCall) goja.Value {
			return shParallel(vm, requireShellAccess(vm, getSB, "sh.parallel"), call)
		}},
		hostAPIMethod{"checkAll", func(call goja.FunctionCall) goja.Value {
			return shCheckAll(vm, requireShellAccess(vm, getSB, "sh.checkAll"), call)
		}},
		hostAPIMethod{"spawn", func(call goja.FunctionCall) goja.Value {
			sb := requireShellAccess(vm, getSB, "sh.spawn")
			if len(call.Arguments) < 1 {
				panic(vm.NewTypeError("sh.spawn(command, opts?) requires command"))
			}
			if err := sb.ledger.checkShellQuota(1); err != nil {
				panic(vm.NewGoError(err))
			}
			stdinStr := ""
			if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
				if obj, ok := call.Arguments[1].(*goja.Object); ok {
					if s, ok := (jsOpts{obj}).optString("stdin"); ok {
						stdinStr = s
					}
				}
			}
			sb.shellExecuted = true
			if err := sb.commitStaged(); err != nil {
				panic(vm.NewGoError(err))
			}
			sb.disableCommittedData()
			cmdStr := call.Arguments[0].String()
			sb.recordAuditShellCmd(cmdStr)
			job, err := globalJobs.Spawn(sb.root, cmdStr, stdinStr)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			sb.ledger.recordStep(fmt.Sprintf("sh.spawn(%q)", shortStepArg(cmdStr, 40)))
			return vm.ToValue(map[string]any{
				"jobId":   job.id,
				"running": true,
				"cmd":     cmdStr,
			})
		}},
		hostAPIMethod{"jobs", func(call goja.FunctionCall) goja.Value {
			_ = requireShellAccess(vm, getSB, "sh.jobs")
			return vm.ToValue(globalJobs.List())
		}},
		hostAPIMethod{"wait", func(call goja.FunctionCall) goja.Value {
			sb := requireShellAccess(vm, getSB, "sh.wait")
			const sig = "sh.wait(jobId, waitMs?)"
			if len(call.Arguments) < 1 {
				panic(vm.NewTypeError(sig + " requires jobId"))
			}
			id := requireJSPosInt(vm, call.Arguments[0], sig, "jobId")
			waitMs := 5000
			if len(call.Arguments) >= 2 {
				if n, ok := optJSNonNegInt(vm, call.Arguments[1], sig, "waitMs"); ok {
					waitMs = n
				}
			}
			sb.shellExecuted = true
			res, err := globalJobs.Wait(sb.ctx, id, waitMs)
			sb.invalidateCommittedData()
			if err != nil {
				panic(vm.NewGoError(err))
			}
			return vm.ToValue(res)
		}},
		hostAPIMethod{"kill", func(call goja.FunctionCall) goja.Value {
			sb := requireShellAccess(vm, getSB, "sh.kill")
			const sig = "sh.kill(jobId)"
			if len(call.Arguments) < 1 {
				panic(vm.NewTypeError(sig + " requires jobId"))
			}
			id := requireJSPosInt(vm, call.Arguments[0], sig, "jobId")
			sb.shellExecuted = true
			res, err := globalJobs.Kill(id)
			sb.invalidateCommittedData()
			if err != nil {
				panic(vm.NewGoError(err))
			}
			return vm.ToValue(res)
		}},
	))
	return dollarVal
}

func requireShellAccess(vm *goja.Runtime, getSB func() *sandbox, method string) *sandbox {
	sb := getSB()
	if sb.readOnly {
		panic(vm.NewGoError(errors.New(method + " is disabled in read-only mode (code_read)")))
	}
	if sb.dryRun {
		panic(vm.NewGoError(errors.New(method + " is disabled in dry-run mode (dryRun=true)")))
	}
	if !sb.allowShell {
		panic(vm.NewGoError(errors.New(method + " is disabled (allowShell=false)")))
	}
	return sb
}

func runShellWithOpts(vm *goja.Runtime, sb *sandbox, cmdStr string, optsVal goja.Value) goja.Value {
	if err := sb.ledger.checkShellQuota(1); err != nil {
		panic(vm.NewGoError(err))
	}
	opts := parseShellRunOpts(vm, optsVal, "sh.run", true, true)
	t0 := time.Now()
	detached, job, code, stdout, stderr, timedOut, err := sb.execShellWithDetach(cmdStr, opts.stdin, opts.detachAfterMs)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if detached {
		if opts.autoPrint {
			sb.out.WriteString(fmt.Sprintf("[detached job #%d] %s\n", job.id, cmdStr))
		}
		sb.ledger.recordStep(fmt.Sprintf("sh.run(%q -> detached #%d)", shortStepArg(cmdStr, 40), job.id))
		return vm.ToValue(map[string]any{
			"detached":  true,
			"running":   true,
			"ok":        false,
			"jobId":     job.id,
			"code":      0,
			"stdout":    stdout,
			"stderr":    stderr,
			"timedOut":  false,
			"elapsedMs": time.Since(t0).Milliseconds(),
		})
	}
	stdout, stderr = filterShellStreams(stdout, stderr, code, opts, true)
	if opts.autoPrint {
		if stdout != "" {
			sb.out.WriteString(strings.TrimRight(stdout, "\n") + "\n")
		}
		if stderr != "" {
			sb.out.WriteString("[stderr]\n" + strings.TrimRight(stderr, "\n") + "\n")
		}
		if code != 0 {
			sb.out.WriteString(fmt.Sprintf("[exit code %d]\n", code))
		}
	}
	sb.ledger.recordStep(fmt.Sprintf("sh.run(%q)", shortStepArg(cmdStr, 40)))
	return makeShellResultObject(vm, code, stdout, stderr, timedOut, time.Since(t0).Milliseconds())
}

func shTmpFile(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	if len(call.Arguments) < 2 {
		panic(vm.NewTypeError("sh.tmpFile(name, content) requires name and content"))
	}
	name := strings.TrimSpace(call.Arguments[0].String())
	if name == "" {
		panic(vm.NewTypeError("sh.tmpFile: name cannot be empty"))
	}
	if filepath.IsAbs(name) {
		panic(vm.NewTypeError("sh.tmpFile: name must be a relative filename, not an absolute path"))
	}
	dir, err := sb.ensureTmpDir()
	if err != nil {
		panic(vm.NewGoError(err))
	}
	target := filepath.Clean(filepath.Join(dir, name))
	rel, err := filepath.Rel(dir, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == "." {
		panic(vm.NewGoError(fmt.Errorf("sh.tmpFile: filename %q escapes temp directory", name)))
	}
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		panic(vm.NewGoError(err))
	}
	content := call.Arguments[1].String()
	if err := os.WriteFile(target, []byte(content), 0600); err != nil {
		panic(vm.NewGoError(err))
	}
	return vm.ToValue(target)
}

func shCheck(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError("sh.check(command, optsOrFilterRegex?) requires command"))
	}
	if err := sb.ledger.checkShellQuota(1); err != nil {
		panic(vm.NewGoError(err))
	}
	var optsVal goja.Value
	if len(call.Arguments) >= 2 {
		optsVal = call.Arguments[1]
	}
	opts := parseShellCheckOpts(vm, optsVal, "sh.check", true)
	cmdStr := call.Arguments[0].String()
	t0 := time.Now()
	detached, job, code, stdout, stderr, timedOut, err := sb.execShellWithDetach(cmdStr, opts.stdin, opts.detachAfterMs)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if detached {
		sb.ledger.recordStep(fmt.Sprintf("sh.check(%q -> detached #%d)", shortStepArg(cmdStr, 40), job.id))
		return vm.ToValue(map[string]any{
			"ok":         false,
			"detached":   true,
			"running":    true,
			"jobId":      job.id,
			"code":       0,
			"timedOut":   false,
			"totalLines": 0,
			"matchCount": 0,
			"matches":    []string{},
			"tail":       []string{},
		})
	}
	chk := distillCheckOutputScoped(sb.sessionID, sb.root, code, stdout, stderr, timedOut, opts.filterRe, opts.maxMatches, opts.tailLines, opts.contextLines)
	if !chk.OK {
		sb.ledger.recordFailedCheck(cmdStr, chk.Code, chk.TimedOut, chk.failureSummary(), chk.OutputId)
	}
	sb.ledger.recordStep(fmt.Sprintf("sh.check(%q)", shortStepArg(cmdStr, 40)))
	return vm.ToValue(chk.toMap(time.Since(t0).Milliseconds(), ""))
}

func execParallelShellCommands(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall, method string, parseStdin func(optsVal goja.Value) string) ([]string, []parallelCmdResult, bool) {
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError(fmt.Sprintf("%s(commands, opts?) requires an array of commands", method)))
	}
	cmds := extractStringSlice(vm, sb.ctx, call.Arguments[0], method)
	if len(cmds) == 0 {
		return nil, nil, false
	}
	if err := sb.ledger.checkShellQuota(len(cmds)); err != nil {
		panic(vm.NewGoError(err))
	}
	var optsVal goja.Value
	if len(call.Arguments) >= 2 {
		optsVal = call.Arguments[1]
	}
	stdin := ""
	if parseStdin != nil {
		stdin = parseStdin(optsVal)
	}
	sb.shellExecuted = true
	if err := sb.commitStaged(); err != nil {
		panic(vm.NewGoError(err))
	}
	sb.invalidateCommittedData()
	for _, c := range cmds {
		sb.recordAuditShellCmd(c)
	}
	rawResults := runParallelCommands(sb.ctx, sb.root, cmds, stdin)
	sb.invalidateGlobalGitValidationCache()
	return cmds, rawResults, true
}

func shParallel(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	var opts shellRunOpts
	cmds, rawResults, ok := execParallelShellCommands(vm, sb, call, "sh.parallel", func(optsVal goja.Value) string {
		opts = parseShellRunOpts(vm, optsVal, "sh.parallel", false, false)
		return opts.stdin
	})
	if !ok {
		return vm.ToValue([]any{})
	}
	sb.ledger.recordStep(fmt.Sprintf("sh.parallel(%d cmds)", len(cmds)))
	outArr := make([]goja.Value, len(rawResults))
	for i, r := range rawResults {
		outStr, errStr := filterShellStreams(r.stdout, r.stderr, r.code, opts, false)
		if opts.autoPrint {
			sb.out.WriteString(fmt.Sprintf("[%d: %s -> code=%d]\n", i, r.cmd, r.code))
			if outStr != "" {
				sb.out.WriteString(strings.TrimRight(outStr, "\n") + "\n")
			}
			if errStr != "" {
				sb.out.WriteString("[stderr]\n" + strings.TrimRight(errStr, "\n") + "\n")
			}
		}
		outArr[i] = makeShellResultObject(vm, r.code, outStr, errStr, r.timedOut, r.durationMs)
	}
	return vm.ToValue(outArr)
}

func shCheckAll(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	var opts shellCheckOpts
	cmds, rawResults, ok := execParallelShellCommands(vm, sb, call, "sh.checkAll", func(optsVal goja.Value) string {
		opts = parseShellCheckOpts(vm, optsVal, "sh.checkAll", false)
		return opts.stdin
	})
	if !ok {
		return vm.ToValue(map[string]any{"ok": true, "total": 0, "passedCount": 0, "failedCount": 0, "results": []any{}})
	}
	results := make([]map[string]any, len(rawResults))
	passedCount, failedCount := 0, 0
	for i, r := range rawResults {
		chk := distillCheckOutputScoped(sb.sessionID, sb.root, r.code, r.stdout, r.stderr, r.timedOut, opts.filterRe, opts.maxMatches, opts.tailLines, opts.contextLines)
		if chk.OK {
			passedCount++
		} else {
			failedCount++
			sb.ledger.recordFailedCheck(r.cmd, chk.Code, chk.TimedOut, chk.failureSummary(), chk.OutputId)
		}
		results[i] = chk.toMap(r.durationMs, r.cmd)
	}
	sb.ledger.recordStep(fmt.Sprintf("sh.checkAll(%d cmds)", len(cmds)))
	return vm.ToValue(map[string]any{
		"ok":          failedCount == 0,
		"total":       len(results),
		"passedCount": passedCount,
		"failedCount": failedCount,
		"results":     results,
	})
}
