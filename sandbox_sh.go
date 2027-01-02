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

var shDescriptor = newHostAPIDescriptor(
	hostAPIMethodEntry{"$", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		sb := requireShellAccess(vm, getSB, "sh.$")
		cmdStr := buildShellTemplateCommand(vm, sb.ctx, call)
		return runShellWithOpts(vm, sb, cmdStr, nil)
	}},
	hostAPIMethodEntry{"quote", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		sb := getSB()
		if len(call.Arguments) == 0 {
			return vm.ToValue("''")
		}
		return vm.ToValue(shQuoteJSValue(vm, sb.ctx, call.Arguments[0]))
	}},
	hostAPIMethodEntry{"tmpDir", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		sb := requireShellAccess(vm, getSB, "sh.tmpDir")
		dir, err := sb.ensureTmpDir()
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return vm.ToValue(dir)
	}},
	hostAPIMethodEntry{"tmpFile", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return shTmpFile(vm, requireShellAccess(vm, getSB, "sh.tmpFile"), call)
	}},
	hostAPIMethodEntry{"run", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		sb := requireShellAccess(vm, getSB, "sh.run")
		cmdStr := requireJSStringArg(vm, call, 0, "sh.run(command, opts?)", "command")
		var optsVal goja.Value
		if len(call.Arguments) >= 2 {
			optsVal = call.Arguments[1]
		}
		return runShellWithOpts(vm, sb, cmdStr, optsVal)
	}},
	hostAPIMethodEntry{"check", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return shCheck(vm, requireShellAccess(vm, getSB, "sh.check"), call)
	}},
	hostAPIMethodEntry{"parallel", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return shParallel(vm, requireShellAccess(vm, getSB, "sh.parallel"), call)
	}},
	hostAPIMethodEntry{"checkAll", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		return shCheckAll(vm, requireShellAccess(vm, getSB, "sh.checkAll"), call)
	}},
	hostAPIMethodEntry{"spawn", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		const sig = "sh.spawn(command, opts?)"
		sb := requireShellAccess(vm, getSB, "sh.spawn")
		cmdStr := requireJSStringArg(vm, call, 0, sig, "command")
		stdinStr := ""
		if len(call.Arguments) >= 2 && !isJSNullish(call.Arguments[1]) {
			if _, isArr := isJSArray(call.Arguments[1]); isArr {
				panic(vm.NewTypeError(`sh.spawn(command, opts?) takes a single shell command string (e.g. sh.spawn("go build ./...")), not an args array`))
			}
			o := optJSPlainObject(vm, call.Arguments[1], sig, "opts")
			o.rejectUnknown(vm, sig, "stdin")
			if s, ok := o.optString(vm, "stdin", sig); ok {
				stdinStr = s
			}
		}
		if err := sb.ledger.checkShellQuota(1); err != nil {
			panic(vm.NewGoError(err))
		}
		sb.shellExecuted = true
		if err := sb.commitStaged(); err != nil {
			panic(vm.NewGoError(err))
		}
		sb.disableCommittedData()
		sb.recordAuditShellCmd(cmdStr)
		job, err := globalJobs.Spawn(sb.sessionID, sb.root, cmdStr, stdinStr)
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
	hostAPIMethodEntry{"jobs", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		sb := requireShellAccess(vm, getSB, "sh.jobs")
		return toJSArrayWithProps(vm, globalJobs.List(sb.sessionID, sb.root), nil)
	}},
	hostAPIMethodEntry{"wait", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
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
		res, err := globalJobs.Wait(sb.ctx, sb.sessionID, sb.root, id, waitMs)
		sb.invalidateCommittedData()
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return makeWaitResultObject(vm, res)
	}},
	hostAPIMethodEntry{"kill", func(vm *goja.Runtime, getSB func() *sandbox, call goja.FunctionCall) goja.Value {
		sb := requireShellAccess(vm, getSB, "sh.kill")
		const sig = "sh.kill(jobId)"
		if len(call.Arguments) < 1 {
			panic(vm.NewTypeError(sig + " requires jobId"))
		}
		id := requireJSPosInt(vm, call.Arguments[0], sig, "jobId")
		sb.shellExecuted = true
		res, err := globalJobs.Kill(sb.sessionID, sb.root, id)
		sb.invalidateCommittedData()
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return vm.ToValue(res)
	}},
)

func bindShellAPIs(vm *goja.Runtime, getSB func() *sandbox, readOnly bool, allowShell bool) (goja.Value, *lazyHostAPI) {
	// sh API (omitted entirely in read-only code_read mode)
	if readOnly {
		_ = vm.Set("sh", goja.Undefined())
		_ = vm.Set("$", goja.Undefined())
		return nil, nil
	}

	shObj, shAPI := newLazyHostAPIPair(vm, getSB, shDescriptor)
	_ = vm.Set("sh", shObj)
	if allowShell {
		dollarVal := shAPI.getNative("$")
		_ = vm.Set("$", dollarVal)
		return dollarVal, shAPI
	}
	_ = vm.Set("$", goja.Undefined())
	return nil, shAPI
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
	detached, job, code, stdout, stderr, timedOut, err := sb.execShellWithDetach(cmdStr, opts.stdin, opts.detachAfterMs, opts.timeoutMs)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if detached {
		if opts.autoPrint {
			sb.out.WriteString(fmt.Sprintf("[detached job #%d] %s\n", job.id, cmdStr))
		}
		sb.ledger.recordStep(fmt.Sprintf("sh.run(%q -> detached #%d)", shortStepArg(cmdStr, 40), job.id))
		return makeDetachedShellResultObject(vm, job.id, stdout, stderr, time.Since(t0).Milliseconds())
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
	const sig = "sh.tmpFile(name, content)"
	name := requireJSTrimmedStringArg(vm, call, 0, sig, "name")
	content := requireJSStringArg(vm, call, 1, sig, "content")
	if filepath.IsAbs(name) {
		panic(vm.NewTypeError("sh.tmpFile: name must be a relative filename, not an absolute path"))
	}
	cleanName := filepath.Clean(name)
	if cleanName == "." || cleanName == ".." || strings.HasPrefix(cleanName, ".."+string(filepath.Separator)) || filepath.IsAbs(cleanName) || filepath.VolumeName(cleanName) != "" {
		panic(vm.NewGoError(fmt.Errorf("sh.tmpFile: filename %q escapes temp directory", name)))
	}
	writeLen := int64(len(content))
	if writeLen > sb.ledger.remainingWriteBytes() {
		panic(vm.NewGoError(writeQuotaExceededError()))
	}
	if err := sb.ledger.checkTmpFileQuota(1); err != nil {
		panic(vm.NewGoError(err))
	}
	if err := sb.ledger.recordWriteBytes(writeLen); err != nil {
		panic(vm.NewGoError(err))
	}
	dir, err := sb.ensureTmpDir()
	if err != nil {
		panic(vm.NewGoError(err))
	}
	target := filepath.Clean(filepath.Join(dir, cleanName))
	rel, err := filepath.Rel(dir, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == "." {
		panic(vm.NewGoError(fmt.Errorf("sh.tmpFile: filename %q escapes temp directory", name)))
	}
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		panic(vm.NewGoError(err))
	}
	if err := os.WriteFile(target, []byte(content), 0600); err != nil {
		panic(vm.NewGoError(err))
	}
	return vm.ToValue(target)
}

func shCheck(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	const sig = "sh.check(command, optsOrFilterRegex?)"
	cmdStr := requireJSStringArg(vm, call, 0, sig, "command")
	for i := 2; i < len(call.Arguments); i++ {
		if !isJSNullish(call.Arguments[i]) {
			panic(vm.NewTypeError(sig + " accepts at most 2 arguments (pass filter inside opts, e.g. { filter: /.../, tailLines: 20 })"))
		}
	}
	var optsVal goja.Value
	if len(call.Arguments) >= 2 {
		optsVal = call.Arguments[1]
	}
	opts := parseShellCheckOpts(vm, optsVal, "sh.check", true)
	if err := sb.ledger.checkShellQuota(1); err != nil {
		panic(vm.NewGoError(err))
	}
	t0 := time.Now()
	detached, job, code, stdout, stderr, timedOut, err := sb.execShellWithDetach(cmdStr, opts.stdin, opts.detachAfterMs, opts.timeoutMs)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if detached {
		sb.ledger.recordStep(fmt.Sprintf("sh.check(%q -> detached #%d)", shortStepArg(cmdStr, 40), job.id))
		return makeDetachedCheckResultObject(vm, job.id, time.Since(t0).Milliseconds(), stdout, stderr)
	}
	chk := distillCheckOutputScoped(sb.sessionID, sb.root, code, stdout, stderr, timedOut, opts.filterRe, opts.maxMatches, opts.tailLines, opts.contextLines)
	if !chk.OK {
		sb.ledger.recordFailedCheck(cmdStr, chk.Code, chk.TimedOut, chk.failureSummary(), chk.OutputId)
	}
	sb.ledger.recordStep(fmt.Sprintf("sh.check(%q)", shortStepArg(cmdStr, 40)))
	return makeCheckResultObject(vm, chk, time.Since(t0).Milliseconds(), "", stdout, stderr)
}

func execParallelShellCommands(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall, method string, parseOpts func(optsVal goja.Value) (stdin string, timeoutMs int)) ([]string, []parallelCmdResult, bool) {
	sig := method + "(commands, opts?)"
	if len(call.Arguments) < 1 {
		panic(vm.NewTypeError(fmt.Sprintf("%s requires an array of command strings", sig)))
	}
	cmds := requireJSStringArray(vm, sb.ctx, call.Arguments[0], sig)
	for i := 2; i < len(call.Arguments); i++ {
		if !isJSNullish(call.Arguments[i]) {
			panic(vm.NewTypeError(fmt.Sprintf("%s accepts at most 2 arguments (pass filter inside opts)", sig)))
		}
	}
	var optsVal goja.Value
	if len(call.Arguments) >= 2 {
		optsVal = call.Arguments[1]
	}
	stdin := ""
	timeoutMs := 0
	if parseOpts != nil {
		stdin, timeoutMs = parseOpts(optsVal)
	}
	if len(cmds) == 0 {
		return nil, nil, false
	}
	if err := sb.ledger.checkShellQuota(len(cmds)); err != nil {
		panic(vm.NewGoError(err))
	}
	sb.shellExecuted = true
	if err := sb.commitStaged(); err != nil {
		panic(vm.NewGoError(err))
	}
	sb.invalidateCommittedData()
	for _, c := range cmds {
		sb.recordAuditShellCmd(c)
	}
	cmdCtx, cancel := withOptionalTimeout(sb.ctx, timeoutMs)
	defer cancel()
	rawResults := runParallelCommands(cmdCtx, sb.root, cmds, stdin)
	sb.invalidateGlobalGitValidationCache()
	return cmds, rawResults, true
}

func shParallel(vm *goja.Runtime, sb *sandbox, call goja.FunctionCall) goja.Value {
	var opts shellRunOpts
	cmds, rawResults, ok := execParallelShellCommands(vm, sb, call, "sh.parallel", func(optsVal goja.Value) (string, int) {
		opts = parseShellRunOpts(vm, optsVal, "sh.parallel", false, true)
		return opts.stdin, opts.timeoutMs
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
	cmds, rawResults, ok := execParallelShellCommands(vm, sb, call, "sh.checkAll", func(optsVal goja.Value) (string, int) {
		opts = parseShellCheckOpts(vm, optsVal, "sh.checkAll", false)
		return opts.stdin, opts.timeoutMs
	})
	if !ok {
		return vm.ToValue(map[string]any{"ok": true, "total": 0, "passedCount": 0, "failedCount": 0, "results": []any{}})
	}
	results := make([]any, len(rawResults))
	passedCount, failedCount := 0, 0
	for i, r := range rawResults {
		chk := distillCheckOutputScoped(sb.sessionID, sb.root, r.code, r.stdout, r.stderr, r.timedOut, opts.filterRe, opts.maxMatches, opts.tailLines, opts.contextLines)
		if chk.OK {
			passedCount++
		} else {
			failedCount++
			sb.ledger.recordFailedCheck(r.cmd, chk.Code, chk.TimedOut, chk.failureSummary(), chk.OutputId)
		}
		results[i] = makeCheckResultObject(vm, chk, r.durationMs, r.cmd, r.stdout, r.stderr)
	}
	sb.ledger.recordStep(fmt.Sprintf("sh.checkAll(%d cmds)", len(cmds)))
	return vm.ToValue(map[string]any{
		"ok":          failedCount == 0,
		"total":       len(results),
		"passedCount": passedCount,
		"failedCount": failedCount,
		"results":     vm.NewArray(results...),
	})
}
