package main

import (
	"context"
	"time"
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
		if head < len(lines) && tail < len(lines)-head {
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
	timeoutMs     int
	grepRe        *regexp.Regexp
	autoPrint     bool
}

func parseShellRunOpts(vm *goja.Runtime, optsVal goja.Value, label string, allowDetach, strictObject bool) shellRunOpts {
	var opts shellRunOpts
	if isJSNullish(optsVal) {
		return opts
	}
	obj, ok := isJSPlainObject(optsVal)
	if !ok {
		if strictObject {
			if _, isArr := isJSArray(optsVal); isArr {
				if label == "sh.run" {
					panic(vm.NewTypeError(fmt.Sprintf(`%s(command, opts?) takes a single shell command string (e.g. %s("go build ./...")), not an args array`, label, label)))
				}
				panic(vm.NewTypeError(fmt.Sprintf("%s(commands, opts?): second argument must be an options object, not an array", label)))
			}
			if label == "sh.parallel" {
				panic(vm.NewTypeError(fmt.Sprintf("%s(commands, opts?): second argument must be an options object", label)))
			}
			panic(vm.NewTypeError(fmt.Sprintf("%s(command, opts?): second argument must be an options object", label)))
		}
		return opts
	}
	o := jsOpts{obj}
	if allowDetach {
		o.rejectUnknown(vm, label, "stdin", "head", "headLines", "tail", "tailLines", "detachAfterMs", "timeoutMs", "timeout", "grep", "filter", "print")
	} else {
		o.rejectUnknown(vm, label, "stdin", "head", "headLines", "tail", "tailLines", "timeoutMs", "timeout", "grep", "filter", "print")
	}
	if s, ok := o.optString(vm, "stdin", label); ok {
		opts.stdin = s
	}
	if n, ok := o.optPosIntAlias(vm, label, "head", "headLines"); ok {
		opts.head = n
	}
	if n, ok := o.optPosIntAlias(vm, label, "tail", "tailLines"); ok {
		opts.tail = n
	}
	if allowDetach {
		if n, ok := o.optNonNegInt(vm, "detachAfterMs", label); ok {
			opts.detachAfterMs = n
		}
	}
	if n, ok := o.optNonNegIntAlias(vm, label, "timeoutMs", "timeout"); ok {
		opts.timeoutMs = n
	}
	if re, ok := optJSOptsAlias(o, func(key string, v goja.Value) *regexp.Regexp {
		_, r := parseRegexArgWithLabel(vm, v, label, key+" option")
		return r
	}, "grep", "filter"); ok {
		opts.grepRe = re
	}
	if b, ok := o.optBool(vm, "print", label); ok {
		opts.autoPrint = b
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
	timeoutMs     int
}

func parseShellCheckOpts(vm *goja.Runtime, optsVal goja.Value, label string, allowDetach bool) shellCheckOpts {
	opts := shellCheckOpts{
		filterRe:     defaultCheckFailRe,
		maxMatches:   50,
		tailLines:    15,
		contextLines: 3,
	}
	if isJSNullish(optsVal) {
		return opts
	}
	if _, isArr := isJSArray(optsVal); isArr {
		if label == "sh.check" {
			panic(vm.NewTypeError(`sh.check(command, optsOrFilterRegex?) takes a single shell command string (e.g. sh.check("go build ./...")), not an args array`))
		}
		panic(vm.NewTypeError(fmt.Sprintf("%s: second argument must be an options object or filter RegExp, not an array", label)))
	}
	if obj, ok := isJSPlainObject(optsVal); ok {
		o := jsOpts{obj}
		if allowDetach {
			o.rejectUnknown(vm, label, "filter", "grep", "maxMatches", "maxHits", "maxResults", "limit", "max", "tailLines", "tail", "contextLines", "context", "stdin", "detachAfterMs", "timeoutMs", "timeout")
		} else {
			o.rejectUnknown(vm, label, "filter", "grep", "maxMatches", "maxHits", "maxResults", "limit", "max", "tailLines", "tail", "contextLines", "context", "stdin", "timeoutMs", "timeout")
		}
		if re, ok := optJSOptsAlias(o, func(key string, v goja.Value) *regexp.Regexp {
			_, r := parseRegexArgWithLabel(vm, v, label, key+" option")
			return r
		}, "filter", "grep"); ok {
			opts.filterRe = re
		}
		if n, ok := o.optPosIntAlias(vm, label, "maxMatches", "maxHits", "maxResults", "limit", "max"); ok {
			opts.maxMatches = min(n, maxCheckMatches)
		}
		if n, ok := o.optNonNegIntAlias(vm, label, "tailLines", "tail"); ok {
			opts.tailLines = min(n, maxCheckTailLines)
		}
		if n, ok := o.optNonNegIntAlias(vm, label, "contextLines", "context"); ok {
			opts.contextLines = min(n, maxCheckContextLines)
		}
		if s, ok := o.optString(vm, "stdin", label); ok {
			opts.stdin = s
		}
		if allowDetach {
			if n, ok := o.optNonNegInt(vm, "detachAfterMs", label); ok {
				opts.detachAfterMs = n
			}
		}
		if n, ok := o.optNonNegIntAlias(vm, label, "timeoutMs", "timeout"); ok {
			opts.timeoutMs = n
		}
	} else {
		_, isStr := asJSString(optsVal)
		isRe := isJSRegExp(optsVal)
		if !isStr && !isRe {
			panic(vm.NewTypeError(fmt.Sprintf("%s: second argument must be an options object, regex string, or RegExp", label)))
		}
		_, opts.filterRe = parseRegexArgWithLabel(vm, optsVal, label, "filter argument")
	}
	return opts
}

func withOptionalTimeout(parent context.Context, timeoutMs int) (context.Context, context.CancelFunc) {
	if timeoutMs <= 0 {
		return parent, func() {}
	}
	return context.WithTimeout(parent, time.Duration(timeoutMs)*time.Millisecond)
}

func (s *sandbox) runShellCommand(cmdStr, stdinStr string, timeoutMs int) (code int, stdout string, stderr string, timedOut bool, err error) {
	s.shellExecuted = true
	s.recordAuditShellCmd(cmdStr)
	if err := s.commitStaged(); err != nil {
		return -1, "", "", false, err
	}
	s.invalidateCommittedData()
	cmdCtx, cancel := withOptionalTimeout(s.ctx, timeoutMs)
	defer cancel()
	code, stdout, stderr, timedOut = runShellCmdRaw(cmdCtx, s.root, cmdStr, stdinStr)
	return code, stdout, stderr, timedOut, nil
}

func (s *sandbox) execShellWithDetach(cmdStr, stdinStr string, detachAfterMs, timeoutMs int) (detached bool, job *bgJob, code int, stdout string, stderr string, timedOut bool, err error) {
	s.shellExecuted = true
	if detachAfterMs > 0 {
		s.recordAuditShellCmd(cmdStr)
		if err := s.commitStaged(); err != nil {
			return false, nil, -1, "", "", false, err
		}
		s.invalidateCommittedData()
		cmdCtx, cancel := withOptionalTimeout(s.ctx, timeoutMs)
		defer cancel()
		detached, job, code, stdout, stderr, timedOut, err = globalJobs.RunWithDetach(cmdCtx, s.sessionID, s.root, cmdStr, stdinStr, detachAfterMs)
		if detached {
			s.disableCommittedData()
		} else {
				}
		return detached, job, code, stdout, stderr, timedOut, err
	}
	code, stdout, stderr, timedOut, err = s.runShellCommand(cmdStr, stdinStr, timeoutMs)
	return false, nil, code, stdout, stderr, timedOut, err
}
