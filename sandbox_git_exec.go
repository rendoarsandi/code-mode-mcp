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
	"sync"
	"time"

	"code-mode-mcp/internal/safepath"

	"github.com/dop251/goja"
)

type gitConfigOverride struct {
	key   string
	value string
}

var gitBlockedEnvExact = map[string]bool{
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

type lookPathCacheEntry struct {
	pathEnv  string
	resolved string
}

var (
	lookPathCacheMu sync.RWMutex
	lookPathCache   = make(map[string]lookPathCacheEntry, 4)
)

func cachedLookPath(bin string) string {
	pathEnv := os.Getenv("PATH")
	lookPathCacheMu.RLock()
	if ent, ok := lookPathCache[bin]; ok && ent.pathEnv == pathEnv && ent.resolved != "" {
		lookPathCacheMu.RUnlock()
		return ent.resolved
	}
	lookPathCacheMu.RUnlock()
	resolved, err := exec.LookPath(bin)
	if err != nil || resolved == "" {
		return bin
	}
	lookPathCacheMu.Lock()
	lookPathCache[bin] = lookPathCacheEntry{pathEnv: pathEnv, resolved: resolved}
	lookPathCacheMu.Unlock()
	return resolved
}

func gitSafeEnv(overrides []gitConfigOverride, ceilingDir string) []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+6+len(overrides)*2)
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(key)
		if gitBlockedEnvExact[upper] || strings.HasPrefix(upper, "GIT_CONFIG_KEY_") || strings.HasPrefix(upper, "GIT_CONFIG_VALUE_") {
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
		"-c", "core.excludesFile=" + os.DevNull,
		"-c", "diff.orderFile=" + os.DevNull,
		"-c", "mailmap.file=" + os.DevNull,
		"-c", "log.mailmap=false",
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

	cmd := exec.CommandContext(gitCtx, cachedLookPath("git"), fullArgs...)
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

func extractGitPathsOpt(vm *goja.Runtime, ctx context.Context, o jsOpts, fnName string) []string {
	paths, _ := o.optStringSliceAlias(vm, ctx, fnName, "path", "paths")
	return paths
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
