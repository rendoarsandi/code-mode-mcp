package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"code-mode-mcp/internal/safepath"

	"github.com/dop251/goja"
)

type gitConfigOverride struct {
	key   string
	value string
}

func gitSafeEnv(overrides []gitConfigOverride, ceilingDir string) []string {
	blockedExact := map[string]bool{
		"GIT_CONFIG_NOSYSTEM":              true,
		"GIT_CONFIG_GLOBAL":                true,
		"GIT_CONFIG_PARAMETERS":            true,
		"GIT_CONFIG_COUNT":                 true,
		"GIT_CONFIG":                       true,
		"GIT_ATTR_NOSYSTEM":                true,
		"GIT_ATTR_NOGLOBAL":                true,
		"GIT_TERMINAL_PROMPT":              true,
		"GIT_EXTERNAL_DIFF":                true,
		"GIT_PAGER":                        true,
		"GIT_EDITOR":                       true,
		"GIT_SEQUENCE_EDITOR":              true,
		"GIT_SSH":                          true,
		"GIT_SSH_COMMAND":                  true,
		"GIT_ASKPASS":                      true,
		"SSH_ASKPASS":                      true,
		"GIT_DIR":                          true,
		"GIT_WORK_TREE":                    true,
		"GIT_COMMON_DIR":                   true,
		"GIT_INDEX_FILE":                   true,
		"GIT_OBJECT_DIRECTORY":             true,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
		"GIT_CEILING_DIRECTORIES":          true,
		"GIT_EXEC_PATH":                    true,
		"GIT_TEMPLATE_DIR":                 true,
		"GIT_FSMONITOR_TEST":               true,
		"GIT_NO_LAZY_FETCH":                true,
	}
	env := os.Environ()
	out := make([]string, 0, len(env)+6+len(overrides)*2)
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(key)
		if blockedExact[upper] || strings.HasPrefix(upper, "GIT_CONFIG_KEY_") || strings.HasPrefix(upper, "GIT_CONFIG_VALUE_") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_LAZY_FETCH=1",
	)
	if ceilingDir != "" {
		out = append(out, "GIT_CEILING_DIRECTORIES="+ceilingDir)
	}
	if len(overrides) > 0 {
		out = append(out, "GIT_CONFIG_COUNT="+strconv.Itoa(len(overrides)))
		for i, ov := range overrides {
			idx := strconv.Itoa(i)
			out = append(out,
				"GIT_CONFIG_KEY_"+idx+"="+ov.key,
				"GIT_CONFIG_VALUE_"+idx+"="+ov.value,
			)
		}
	}
	return out
}

func (s *sandbox) gitBoundaryRoot() string {
	if s.configuredRoot != "" {
		return s.configuredRoot
	}
	return s.root
}

func (s *sandbox) getValidatedGitConfigOverrides(boundaryRoot string) ([]gitConfigOverride, error) {
	if s.ctx != nil {
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
	}
	key := gitValidationCacheKey{
		root:         s.root,
		boundaryRoot: boundaryRoot,
	}
	if !s.gitValidationCacheDisabled && s.gitValidationCache != nil {
		if cached, ok := s.gitValidationCache[key]; ok {
			return cloneGitConfigOverrides(cached.overrides), nil
		}
	}

	globalCacheAllowed := !s.gitValidationCacheDisabled &&
		!globalJobs.HasRunningJobs() &&
		isDefaultCollectGitConfigOverridesFn() &&
		strings.TrimSpace(s.root) != ""

	var globalKey gitValidationCacheKey
	hasGlobalKey := false
	if globalCacheAllowed {
		canonBoundary, berr := canonicalizeGitBoundary(boundaryRoot)
		if berr == nil {
			if canonStart, serr := safepath.ResolveCanonicalPath(s.root); serr == nil {
				globalKey = gitValidationCacheKey{
					root:         canonStart,
					boundaryRoot: canonBoundary,
				}
				hasGlobalKey = true
				if cached, fp, ok := globalGitValidation.getVerifiedWithFingerprint(globalKey); ok {
					if s.gitValidationCache == nil {
						s.gitValidationCache = make(map[gitValidationCacheKey]globalGitValidationCacheEntry, 1)
					}
					s.gitValidationCache[key] = globalGitValidationCacheEntry{
						overrides:   cloneGitConfigOverrides(cached),
						fingerprint: fp,
					}
					return cached, nil
				}
			}
		}
	}

	var (
		overrides []gitConfigOverride
		fp        *gitValidationFingerprint
		err       error
	)
	if globalCacheAllowed && hasGlobalKey {
		overrides, fp, err = collectDangerousGitConfigOverridesWithFingerprint(s.ctx, s.root, boundaryRoot, globalGitValidation.maxFingerprintPaths())
	} else {
		overrides, err = collectGitConfigOverridesFn(s.ctx, s.root, boundaryRoot)
	}
	if err != nil {
		return nil, err
	}
	if globalCacheAllowed && hasGlobalKey && fp != nil && !globalJobs.HasRunningJobs() {
		globalGitValidation.put(globalKey, overrides, fp)
	}
	if !s.gitValidationCacheDisabled {
		if s.gitValidationCache == nil {
			s.gitValidationCache = make(map[gitValidationCacheKey]globalGitValidationCacheEntry, 1)
		}
		s.gitValidationCache[key] = globalGitValidationCacheEntry{
			overrides:   cloneGitConfigOverrides(overrides),
			fingerprint: fp,
		}
	}
	return cloneGitConfigOverrides(overrides), nil
}

func (s *sandbox) runGit(args ...string) (string, error) {
	out, _, err := s.runGitWithLimit(0, args...)
	return out, err
}

func (s *sandbox) runGitWithLimit(maxLines int, args ...string) (string, bool, error) {
	safeArgs := []string{
		"--no-pager",
		"--no-optional-locks",
		"--no-lazy-fetch",
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "core.pager=cat",
		"-c", "core.editor=false",
		"-c", "core.sshCommand=false",
		"-c", "core.alternateRefsCommand=false",
		"-c", "diff.external=",
		"-c", "diff.submodule=short",
		"-c", "diff.ignoreSubmodules=all",
		"-c", "status.submoduleSummary=false",
		"-c", "credential.helper=",
		"-c", "protocol.allow=never",
		"-c", "protocol.file.allow=never",
		"-c", "protocol.ext.allow=never",
		"-c", "uploadpack.packObjectsHook=",
		"-c", "core.attributesFile=" + os.DevNull,
		"-c", "log.showSignature=false",
		"-c", "gpg.program=false",
		"-c", "gpg.openpgp.program=false",
		"-c", "gpg.x509.program=false",
		"-c", "gpg.ssh.program=false",
	}
	boundaryRoot := s.gitBoundaryRoot()
	ceilingDir := ""
	if boundaryRoot != "" {
		if parent := filepath.Dir(boundaryRoot); parent != boundaryRoot {
			ceilingDir = parent
		}
	}
	dynOverrides, err := s.getValidatedGitConfigOverrides(boundaryRoot)
	if err != nil {
		return "", false, err
	}
	fullArgs := make([]string, 0, len(safeArgs)+len(args))
	fullArgs = append(fullArgs, safeArgs...)
	fullArgs = append(fullArgs, args...)

	parentCtx := s.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	gitCtx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	cmd := exec.CommandContext(gitCtx, "git", fullArgs...)
	cmd.Dir = s.root
	cmd.Env = gitSafeEnv(dynOverrides, ceilingDir)
	cmd.WaitDelay = 2 * time.Second
	stdout := &quotaBoundedWriter{
		maxBytes: maxReadBytesPerExec,
		maxLines: maxLines,
		ledger:   s.ledger,
		cancel:   cancel,
	}
	stderr := &cappedSyncBuffer{maxSize: maxGitStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err = cmd.Run()
	quotaErr, linesExceeded := stdout.status()
	if quotaErr != nil {
		return "", false, quotaErr
	}
	if linesExceeded && parentCtx.Err() == nil {
		return stdout.String(), true, nil
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		} else if stderr.Total() > maxGitStderrBytes {
			msg += fmt.Sprintf(" ... [stderr truncated: showed %d/%d bytes]", maxGitStderrBytes, stderr.Total())
		}
		return stdout.String(), false, errors.New(msg)
	}
	return stdout.String(), false, nil
}

func validateGitRef(ref, fnName string) error {
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("%s: revision %q cannot start with '-'", fnName, ref)
	}
	if strings.ContainsAny(ref, "\x00\n\r") {
		return fmt.Errorf("%s: revision contains invalid control characters", fnName)
	}
	return nil
}

func extractGitPathsOpt(vm *goja.Runtime, ctx context.Context, obj *goja.Object, fnName string) []string {
	if pv := obj.Get("path"); pv != nil && !goja.IsUndefined(pv) && !goja.IsNull(pv) {
		return extractStringSlice(vm, ctx, pv, fnName)
	}
	if pv := obj.Get("paths"); pv != nil && !goja.IsUndefined(pv) && !goja.IsNull(pv) {
		return extractStringSlice(vm, ctx, pv, fnName)
	}
	return nil
}

func runGitWithPaths(vm *goja.Runtime, sb *sandbox, args []string, paths []string, maxLines int) goja.Value {
	if len(paths) > 0 {
		args = append(args, "--")
		for _, p := range paths {
			_, rel, err := sb.resolvePath(p)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			args = append(args, rel)
		}
	}
	out, truncated, err := sb.runGitWithLimit(maxLines, args...)
	if err != nil {
		panic(vm.NewGoError(err))
	}
	if truncated {
		return vm.ToValue(strings.TrimSuffix(out, "\n") + fmt.Sprintf("\n... [truncated: showed %d/%d+ lines]", maxLines, maxLines+1))
	}
	return vm.ToValue(limitOutputLines(strings.TrimSpace(out), maxLines))
}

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
			sb := getSB()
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
		},
		"show": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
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
		},
	}
}
