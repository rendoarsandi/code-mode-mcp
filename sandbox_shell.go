package main

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/dop251/goja"
)

func limitOutputLines(text string, maxLines int) string {
	if maxLines <= 0 || text == "" {
		return text
	}
	lines := strings.Split(text, "\n")
	if len(lines) <= maxLines {
		return text
	}
	return strings.Join(lines[:maxLines], "\n") + fmt.Sprintf("\n... [truncated: showed %d/%d lines]", maxLines, len(lines))
}

func filterShellOutput(raw string, grepRe *regexp.Regexp, head, tail int) (string, int) {
	if grepRe == nil && head <= 0 && tail <= 0 {
		return raw, 0
	}
	trimmed := strings.TrimRight(raw, "\n")
	if trimmed == "" {
		return "", 0
	}
	lines := strings.Split(trimmed, "\n")
	if grepRe != nil {
		filtered := make([]string, 0, len(lines))
		for _, l := range lines {
			if grepRe.MatchString(l) {
				filtered = append(filtered, l)
			}
		}
		lines = filtered
	}
	matchedCount := len(lines)
	if len(lines) == 0 {
		return "", 0
	}
	if head > 0 && tail > 0 {
		if len(lines) > head+tail {
			omitted := len(lines) - head - tail
			combined := make([]string, 0, head+tail+1)
			combined = append(combined, lines[:head]...)
			combined = append(combined, fmt.Sprintf("... [%d lines omitted] ...", omitted))
			combined = append(combined, lines[len(lines)-tail:]...)
			lines = combined
		}
	} else if head > 0 && len(lines) > head {
		omitted := len(lines) - head
		lines = append(lines[:head:head], fmt.Sprintf("... [%d more lines omitted] ...", omitted))
	} else if tail > 0 && len(lines) > tail {
		omitted := len(lines) - tail
		combined := make([]string, 0, tail+1)
		combined = append(combined, fmt.Sprintf("... [%d earlier lines omitted] ...", omitted))
		combined = append(combined, lines[len(lines)-tail:]...)
		lines = combined
	}
	out := strings.Join(lines, "\n")
	if strings.HasSuffix(raw, "\n") {
		out += "\n"
	}
	return out, matchedCount
}

type shellRunOpts struct {
	stdin         string
	head          int
	tail          int
	detachAfterMs int
	grepRe        *regexp.Regexp
	autoPrint     bool
}

func parseShellRunOpts(vm *goja.Runtime, optsVal goja.Value, label string, allowDetach, strictObject bool) shellRunOpts {
	var opts shellRunOpts
	if optsVal == nil || goja.IsUndefined(optsVal) || goja.IsNull(optsVal) {
		return opts
	}
	obj, ok := optsVal.(*goja.Object)
	if !ok || obj.ClassName() == "RegExp" {
		if strictObject {
			panic(vm.NewTypeError(fmt.Sprintf("%s(command, opts?): second argument must be an options object", label)))
		}
		return opts
	}
	if sv := obj.Get("stdin"); sv != nil && !goja.IsUndefined(sv) && !goja.IsNull(sv) {
		opts.stdin = sv.String()
	}
	if hv := obj.Get("head"); hv != nil && !goja.IsUndefined(hv) && !goja.IsNull(hv) {
		if n := int(hv.ToInteger()); n > 0 {
			opts.head = n
		}
	}
	if tv := obj.Get("tail"); tv != nil && !goja.IsUndefined(tv) && !goja.IsNull(tv) {
		if n := int(tv.ToInteger()); n > 0 {
			opts.tail = n
		}
	}
	if allowDetach {
		if dv := obj.Get("detachAfterMs"); dv != nil && !goja.IsUndefined(dv) && !goja.IsNull(dv) {
			if n := int(dv.ToInteger()); n > 0 {
				opts.detachAfterMs = n
			}
		}
	}
	if gv := obj.Get("grep"); gv != nil && !goja.IsUndefined(gv) && !goja.IsNull(gv) {
		_, opts.grepRe = parseRegexArg(vm, gv, label+" grep")
	}
	if pv := obj.Get("print"); pv != nil && !goja.IsUndefined(pv) && !goja.IsNull(pv) {
		opts.autoPrint = pv.ToBoolean()
	}
	return opts
}

func filterShellStreams(stdout, stderr string, code int, opts shellRunOpts, preserveStderrOnError bool) (string, string) {
	if opts.grepRe == nil && opts.head <= 0 && opts.tail <= 0 {
		return stdout, stderr
	}
	stdout, _ = filterShellOutput(stdout, opts.grepRe, opts.head, opts.tail)
	if stderr != "" {
		filtErr, matchedErr := filterShellOutput(stderr, opts.grepRe, opts.head, opts.tail)
		if preserveStderrOnError && opts.grepRe != nil && code != 0 && matchedErr == 0 {
			// Preserve bounded stderr on non-zero exit so errors aren't hidden by a stdout grep filter.
			errTail := opts.tail
			errHead := opts.head
			if errHead == 0 && errTail == 0 {
				errTail = 30
			}
			stderr, _ = filterShellOutput(stderr, nil, errHead, errTail)
		} else {
			stderr = filtErr
		}
	}
	return stdout, stderr
}

type shellCheckOpts struct {
	filterRe      *regexp.Regexp
	maxMatches    int
	tailLines     int
	contextLines  int
	stdin         string
	detachAfterMs int
}

func parseShellCheckOpts(vm *goja.Runtime, optsVal goja.Value, label string, allowDetach bool) shellCheckOpts {
	opts := shellCheckOpts{
		filterRe:     defaultCheckFailRe,
		maxMatches:   50,
		tailLines:    15,
		contextLines: 3,
	}
	if optsVal == nil || goja.IsUndefined(optsVal) || goja.IsNull(optsVal) {
		return opts
	}
	if obj, ok := optsVal.(*goja.Object); ok && obj.ClassName() != "RegExp" {
		if fv := obj.Get("filter"); fv != nil && !goja.IsUndefined(fv) && !goja.IsNull(fv) {
			_, opts.filterRe = parseRegexArg(vm, fv, label+" filter")
		}
		if mv := obj.Get("maxMatches"); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
			if n := int(mv.ToInteger()); n > 0 {
				opts.maxMatches = n
			}
		}
		if tv := obj.Get("tailLines"); tv != nil && !goja.IsUndefined(tv) && !goja.IsNull(tv) {
			if n := int(tv.ToInteger()); n >= 0 {
				opts.tailLines = n
			}
		}
		if cv := obj.Get("contextLines"); cv != nil && !goja.IsUndefined(cv) && !goja.IsNull(cv) {
			if n := int(cv.ToInteger()); n >= 0 {
				opts.contextLines = n
			}
		}
		if sv := obj.Get("stdin"); sv != nil && !goja.IsUndefined(sv) && !goja.IsNull(sv) {
			opts.stdin = sv.String()
		}
		if allowDetach {
			if dv := obj.Get("detachAfterMs"); dv != nil && !goja.IsUndefined(dv) && !goja.IsNull(dv) {
				if n := int(dv.ToInteger()); n > 0 {
					opts.detachAfterMs = n
				}
			}
		}
	} else {
		_, opts.filterRe = parseRegexArg(vm, optsVal, label+" filter")
	}
	return opts
}

func (s *sandbox) runShellCommand(cmdStr, stdinStr string) (code int, stdout string, stderr string, timedOut bool, err error) {
	s.shellExecuted = true
	if err := s.commitStaged(); err != nil {
		return -1, "", "", false, err
	}
	s.invalidateCommittedData()
	code, stdout, stderr, timedOut = runShellCmdRaw(s.ctx, s.root, cmdStr, stdinStr)
	s.invalidateGlobalGitValidationCache()
	return code, stdout, stderr, timedOut, nil
}

func (s *sandbox) execShellWithDetach(cmdStr, stdinStr string, detachAfterMs int) (detached bool, job *bgJob, code int, stdout string, stderr string, timedOut bool, err error) {
	s.shellExecuted = true
	if detachAfterMs > 0 {
		if err := s.commitStaged(); err != nil {
			return false, nil, -1, "", "", false, err
		}
		s.invalidateCommittedData()
		detached, job, code, stdout, stderr, timedOut, err = globalJobs.RunWithDetach(s.ctx, s.root, cmdStr, stdinStr, detachAfterMs)
		if detached {
			s.disableCommittedData()
		} else {
			s.invalidateGlobalGitValidationCache()
		}
		return detached, job, code, stdout, stderr, timedOut, err
	}
	code, stdout, stderr, timedOut, err = s.runShellCommand(cmdStr, stdinStr)
	return false, nil, code, stdout, stderr, timedOut, err
}
