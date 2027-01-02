package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"code-mode-mcp/internal/safepath"

	"github.com/dop251/goja"
)

const (
	defaultReadTimeoutMs = 15000
	defaultExecTimeoutMs = 90000
	maxTimeoutMs         = 300000
	defaultMaxOutByte    = 9600
	maxOutByteLimit      = 10000
	maxCacheBytes        = 512 * 1024
	maxCachedOutputs     = 8
	maxTailPreserveBytes = 2048
	maxScanFileBytes     = 2 * 1024 * 1024
)

var errFileTooLarge = errors.New("file exceeds maximum scan size")

var defaultSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"dist":         true,
	"build":        true,
	".next":        true,
	"coverage":     true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
	"target":       true,
	".wrangler":    true,
	".cache":       true,
}

var defaultCheckFailRe = regexp.MustCompile(`(?i)(FAIL|ERROR|ERR!|ERR_ASSERTION|Exception|AssertionError|ReferenceError|TypeError|SyntaxError|panic:|fatal:|--- FAIL|not ok|✗|✘|✖)`)

type ExecRequest struct {
	Code           string         `json:"code"`
	Vars           map[string]any `json:"vars,omitempty"`
	Files          StagedFiles    `json:"files,omitempty"`
	Edits          []StagedEdit   `json:"edits,omitempty"`
	Cwd            string         `json:"cwd"`
	FallbackCwd    string         `json:"-"`
	ConfiguredRoot string         `json:"-"`
	RequireCwd     bool           `json:"-"`
	DryRun         bool           `json:"dryRun"`
	ReadOnly       bool           `json:"-"`
	Atomic         *bool          `json:"atomic"`
	DiffMode       string         `json:"diffMode"`
	AllowShell     *bool          `json:"allowShell"`
	TimeoutMs      int            `json:"timeoutMs"`
	MaxOutByte     int            `json:"maxOutputBytes"`
	OutputId       string         `json:"outputId"`
	OutputOffset   int            `json:"outputOffset"`
	SessionId      string         `json:"sessionId"`
	ResetSession   bool           `json:"resetSession"`
}

type ExecResult struct {
	Stdout               string       `json:"stdout"`
	Truncated            bool         `json:"truncated,omitempty"`
	TotalBytes           int          `json:"totalBytes,omitempty"`
	ShownBytes           int          `json:"shownBytes,omitempty"`
	OutputId             string       `json:"outputId,omitempty"`
	OutputOffset         int          `json:"outputOffset,omitempty"`
	NextOffset           int          `json:"nextOffset,omitempty"`
	Result               any          `json:"result,omitempty"`
	DryRun               bool         `json:"dryRun,omitempty"`
	RolledBack           bool         `json:"rolledBack,omitempty"`
	EditedFiles          []string     `json:"editedFiles,omitempty"`
	Diffs                []string     `json:"diffs,omitempty"`
	SyntaxWarnings       []string     `json:"syntaxWarnings,omitempty"`
	FailedChecks         []string     `json:"failedChecks,omitempty"`
	CompletedBeforeError []string     `json:"completedBeforeError,omitempty"`
	RunningJobs          []JobSummary `json:"runningJobs,omitempty"`
	SessionId            string       `json:"sessionId,omitempty"`
	DurationMs           int64        `json:"durationMs"`
	Error                string       `json:"error,omitempty"`
	maxOut               int
	maxOutClamped        bool
	resolvedCwd          string
	resultOutputId       string
	errorOutputId        string
	renderedResult       string
	renderedMapFields    []renderedMapFieldSpan
	classifiedMap        *classifiedMultilineMap
	classifiedSlice      *classifiedSlice
	hasRenderedResult    bool
	renderedDiffsShown   int
}

type sandbox struct {
	root                      string
	realRoot                  string
	pinnedRoot                *safepath.Root
	configuredRoot            string
	dryRun                    bool
	readOnly                  bool
	atomic                    bool
	diffMode                  string
	diffBytes                 int
	syntaxWarnings            []string
	allowShell                bool
	shellExecuted             bool
	hadRunningJobs            bool
	timeout                   time.Duration
	out                       *boundedBuffer
	originals                 map[string]origFileSnap
	originalOrder             []string
	absByRel                  map[string]string
	committedOnDisk           map[string]bool
	committedData             map[string][]byte
	committedDataDisabled     bool
	canonGitBoundarySrc       string
	canonGitBoundary          string
	staged                    map[string][]byte
	stagedOrder               []string
	stagedOrCommittedLayout   map[string]gitDirLayoutMask
	stagedCommonDirs          map[string]map[string][]byte
	committedCommonDirs       map[string]bool
	commonDirDiskCache        map[string]cachedCommonDirRead
	commonDirEntriesDiskCache map[string]bool
	workspaceCommonDirs       *workspaceCommonDirCache
	workspaceCommonDirScanCap int
	netDiffCache              map[string]cachedNetDiff
	tmpDir                    string
	ctx                       context.Context
	ledger                    *execLedger
	scratch                   *scratchConsole
	zipCache                  *zipArchiveCache
	zipVerified               map[string]bool
	dirCache                  safepath.CanonicalDirCache
	resolveHook               func()
	writeResolvedHook         func(resolvedAbs string, data []byte, write func() error) error
	preBatchDiskReadHook      func(resolvedAbs string)
	preBatchSnapshotMaxBytes  int64
	rollbackFailed            bool
	sessionID                 string
	session                   *vmSession
	auditMu                   sync.Mutex
	shellCommands             []string
	netRequests               []auditNetEvent
}

func (s *sandbox) ensureTmpDir() (string, error) {
	if s.tmpDir != "" {
		return s.tmpDir, nil
	}
	var candidates []string
	if envTmp := strings.TrimSpace(os.Getenv("TMPDIR")); envTmp != "" {
		candidates = append(candidates, envTmp)
	}
	if defTmp := strings.TrimSpace(os.TempDir()); defTmp != "" {
		if len(candidates) == 0 || candidates[0] != defTmp {
			candidates = append(candidates, defTmp)
		}
	}
	const termuxTmp = "/data/data/com.termux/files/usr/tmp"
	if st, err := os.Stat(termuxTmp); err == nil && st.IsDir() {
		if !slices.Contains(candidates, termuxTmp) {
			candidates = append(candidates, termuxTmp)
		}
	}
	var lastErr error
	for _, base := range candidates {
		dir, err := os.MkdirTemp(base, "code-mode-*")
		if err == nil {
			s.tmpDir = dir
			return dir, nil
		}
		lastErr = err
	}
	dir, err := os.MkdirTemp("", "code-mode-*")
	if err != nil {
		if lastErr != nil {
			return "", lastErr
		}
		return "", err
	}
	s.tmpDir = dir
	return dir, nil
}

func (s *sandbox) cleanupTmpDir() {
	if s.tmpDir != "" {
		_ = os.RemoveAll(s.tmpDir)
		s.tmpDir = ""
	}
}

var resolveCanonicalDirHook func(string)

func resolveCanonicalDir(dir string) (string, error) {
	if resolveCanonicalDirHook != nil {
		resolveCanonicalDirHook(dir)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(abs)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("does not exist or is not a directory: %s", abs)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	return filepath.Clean(real), nil
}

func rawActiveConfiguredRoot(req ExecRequest) string {
	raw := strings.TrimSpace(req.ConfiguredRoot)
	if raw == "" {
		raw = strings.TrimSpace(getConfiguredRoot())
	}
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("CODE_MODE_CWD"))
	}
	return raw
}

func resolveActiveConfiguredRoot(req ExecRequest) (string, error) {
	raw := rawActiveConfiguredRoot(req)
	if raw == "" {
		return "", nil
	}
	return resolveCanonicalDir(raw)
}

type execConfig struct {
	maxOut        int
	maxOutClamped bool
	timeoutMs     int
	allowShell    bool
	atomic        bool
	hasCode       bool
	hasOutputID   bool
	sessionID     string
}

func prepareExecConfig(req ExecRequest) (execConfig, *ExecResult) {
	maxOut := req.MaxOutByte
	if maxOut <= 0 {
		maxOut = defaultMaxOutByte
	}
	maxOutClamped := maxOut > maxOutByteLimit
	maxOut = min(maxOut, maxOutByteLimit)

	hasOutputID := strings.TrimSpace(req.OutputId) != ""

	if req.ReadOnly && len(req.Files) > 0 {
		res := ExecResult{Error: "files parameter is disabled in read-only mode (code_read)", DurationMs: 0, maxOut: maxOut}
		return execConfig{}, &res
	}
	if req.ReadOnly && len(req.Edits) > 0 {
		res := ExecResult{Error: "edits parameter is disabled in read-only mode (code_read)", DurationMs: 0, maxOut: maxOut}
		return execConfig{}, &res
	}

	if req.OutputOffset < 0 {
		res := ExecResult{Error: "outputOffset must be >= 0", DurationMs: 0, maxOut: maxOut}
		return execConfig{}, &res
	}

	hasCode := strings.TrimSpace(req.Code) != ""
	if hasOutputID && (hasCode || len(req.Files) > 0 || len(req.Edits) > 0 || req.ResetSession) {
		res := ExecResult{Error: "outputId cannot be combined with code, files, edits, or resetSession", DurationMs: 0, maxOut: maxOut}
		return execConfig{}, &res
	}
	if !hasOutputID && !hasCode && len(req.Files) == 0 && len(req.Edits) == 0 {
		msg := "code, files, or edits is required (or pass outputId to read a cached chunk)"
		if req.ReadOnly {
			msg = "code is required (or pass outputId to read a cached chunk)"
		}
		res := ExecResult{Error: msg, DurationMs: 0, maxOut: maxOut}
		return execConfig{}, &res
	}

	timeoutMs := req.TimeoutMs
	if timeoutMs <= 0 {
		if req.ReadOnly {
			timeoutMs = defaultReadTimeoutMs
		} else {
			timeoutMs = defaultExecTimeoutMs
		}
	}
	timeoutMs = min(timeoutMs, maxTimeoutMs)

	allowShell := !req.ReadOnly && !req.DryRun
	if req.AllowShell != nil && !req.ReadOnly && !req.DryRun {
		allowShell = *req.AllowShell
	}
	atomic := true
	if req.Atomic != nil {
		atomic = *req.Atomic
	}

	return execConfig{
		maxOut:        maxOut,
		maxOutClamped: maxOutClamped,
		timeoutMs:     timeoutMs,
		allowShell:    allowShell,
		atomic:        atomic,
		hasCode:       hasCode,
		hasOutputID:   hasOutputID,
		sessionID:     resolveEffectiveSessionID(req.SessionId),
	}, nil
}

func resolveExecWorkspaceRoot(req ExecRequest, stickyCwd string) (string, string, error) {
	configuredRoot, err := resolveActiveConfiguredRoot(req)
	if err != nil {
		return "", "", fmt.Errorf("invalid configured workspace root: %v", err)
	}

	root := strings.TrimSpace(req.Cwd)
	if root == "" && stickyCwd != "" {
		root = stickyCwd
	}
	if root == "" {
		root = strings.TrimSpace(req.FallbackCwd)
	}
	if root == "" && configuredRoot != "" {
		root = configuredRoot
	}
	if root == "" {
		if req.RequireCwd {
			return "", "", errors.New("cwd is required (pass cwd on every call, pass a sessionId whose cwd was already set, or start the server with -cwd / CODE_MODE_CWD)")
		}
		if wd, err := os.Getwd(); err == nil {
			root = wd
		}
	}
	if root != "" && !filepath.IsAbs(root) && configuredRoot != "" {
		root = filepath.Join(configuredRoot, root)
	}
	if configuredRoot != "" && root == configuredRoot {
		return configuredRoot, configuredRoot, nil
	}
	absRoot, err := resolveCanonicalDir(root)
	if err != nil {
		return "", "", fmt.Errorf("invalid cwd: %v", err)
	}
	if configuredRoot != "" && !safepath.IsWithinRoot(configuredRoot, absRoot) {
		return "", "", fmt.Errorf("cwd %q escapes configured workspace root %q", root, configuredRoot)
	}
	return absRoot, configuredRoot, nil
}

// resolveSessionPinnedWorkspaceRoot resolves and pins the workspace root for a
// persistent session (caller must hold sess.mu). On warm unchanged turns where
// the configured root matches, cwd is empty or matches the cached canonical
// root, and the pinned directory still passes VerifyIdentity, it reuses the
// cached canonical roots and *safepath.Root without walking symlinks or
// reopening the directory.
func resolveSessionPinnedWorkspaceRoot(req ExecRequest, sess *vmSession) (string, string, *safepath.Root, error) {
	rawCfg := rawActiveConfiguredRoot(req)
	rawCwd := strings.TrimSpace(req.Cwd)
	if sess.cwdCleared.Swap(false) {
		sess.setCwd("")
	}
	stickyCwd := sess.cwd
	if !req.ResetSession && (stickyCwd == "" || stickyCwd == sess.cachedAbsRoot) {
		if shared := globalSessionPool.getSessionCwd(sess.id); shared != "" {
			stickyCwd = shared
		}
	}

	if sess.pinnedRoot != nil &&
		sess.cachedAbsRoot != "" &&
		stickyCwd == sess.cachedAbsRoot &&
		rawCfg == sess.cachedRawConfiguredRoot &&
		(rawCfg == "" || rawCfg == sess.cachedConfiguredRoot) &&
		(rawCwd == "" || rawCwd == sess.cachedAbsRoot) &&
		sess.pinnedRoot.VerifyIdentity() {
		return sess.cachedAbsRoot, sess.cachedConfiguredRoot, sess.pinnedRoot, nil
	}

	sess.clearPinnedRootLocked()

	absRoot, configuredRoot, err := resolveExecWorkspaceRoot(req, stickyCwd)
	if err != nil {
		return "", "", nil, err
	}
	pinnedRoot, err := safepath.OpenRoot(absRoot)
	if err != nil {
		return absRoot, configuredRoot, nil, fmt.Errorf("invalid cwd: %v", err)
	}
	sess.cachedRawConfiguredRoot = rawCfg
	sess.cachedConfiguredRoot = configuredRoot
	sess.cachedAbsRoot = absRoot
	sess.pinnedRoot = pinnedRoot
	return absRoot, configuredRoot, pinnedRoot, nil
}

func prepareExecSessionVM(sess *vmSession, configuredRoot, absRoot string) (*goja.Runtime, *vmRegExpBudget, *scratchConsole, *sandboxHolder) {
	if sess != nil {
		if configuredRoot == "" || safepath.IsWithinRoot(configuredRoot, absRoot) {
			sess.setCwd(absRoot)
			globalSessionPool.setSessionCwd(sess.id, absRoot)
		}
		sess.lastUsed = time.Now()
		sess.evalCount++
		vm := sess.vm
		vm.ClearInterrupt()
		if sess.holder == nil {
			sess.holder = &sandboxHolder{}
		}
		return vm, sess.budget, sess.scratch, sess.holder
	}
	vm, budget := globalCleanVMPool.acquireWithBudgetWithoutNotify()
	return vm, budget, newScratchConsole(defaultScratchMaxLines), &sandboxHolder{}
}

func newExecSandbox(req ExecRequest, cfg execConfig, absRoot, configuredRoot string, pinnedRoot *safepath.Root, ctx context.Context, scratch *scratchConsole, sess *vmSession) *sandbox {
	sb := &sandbox{
		root:           absRoot,
		realRoot:       absRoot,
		pinnedRoot:     pinnedRoot,
		configuredRoot: configuredRoot,
		dryRun:         req.DryRun,
		readOnly:       req.ReadOnly,
		atomic:         cfg.atomic,
		diffMode:       normalizeDiffMode(req.DiffMode, req.DryRun),
		allowShell:     cfg.allowShell,
		timeout:        time.Duration(cfg.timeoutMs) * time.Millisecond,
		out:            &boundedBuffer{limit: cfg.maxOut},
		ctx:            ctx,
		ledger:         newExecLedger(),
		scratch:        scratch,
		sessionID:      cfg.sessionID,
		session:        sess,
	}
	if !req.ReadOnly {
		sb.originals = make(map[string]origFileSnap)
		sb.absByRel = make(map[string]string)
		sb.committedOnDisk = make(map[string]bool)
		sb.committedData = make(map[string][]byte)
		sb.staged = make(map[string][]byte)
		sb.netDiffCache = make(map[string]cachedNetDiff)
	}
	if sess != nil {
		sb.zipCache = sess.zipCache
	}
	if globalJobs.HasRunningJobs() {
		sb.hadRunningJobs = true
		sb.dirCache.Disable()
	} else if absRoot != "" {
		sb.dirCache.SeedRoot(absRoot)
	}
	return sb
}

func bindExecHostAPIs(vm *goja.Runtime, sess *vmSession, holder *sandboxHolder, sb *sandbox) {
	netEnabled := false
	if np := getGlobalNetPolicy(); np != nil && np.Enabled {
		netEnabled = true
	}
	if sess == nil {
		bindHostAPIsInternal(vm, func() *sandbox { return holder.require(vm) }, sb.readOnly, sb.allowShell)
	} else if !sess.hostAPIsBound || sess.boundReadOnly != sb.readOnly {
		sess.dollarFn, sess.shAPI = bindHostAPIsInternal(vm, func() *sandbox { return holder.require(vm) }, sb.readOnly, sb.allowShell)
		sess.hostAPIsBound = true
		sess.boundReadOnly = sb.readOnly
		sess.boundAllowShell = sb.allowShell
		sess.boundNetEnabled = netEnabled
	} else {
		if !sb.readOnly && sess.boundAllowShell != sb.allowShell {
			if sb.allowShell {
				if sess.dollarFn == nil && sess.shAPI != nil {
					sess.dollarFn = sess.shAPI.getNative("$")
				}
				_ = vm.Set("$", sess.dollarFn)
			} else {
				_ = vm.Set("$", goja.Undefined())
			}
			sess.boundAllowShell = sb.allowShell
		}
		if sess.boundNetEnabled != netEnabled {
			bindNetAPIs(vm, func() *sandbox { return holder.require(vm) }, sb.readOnly)
			sess.boundNetEnabled = netEnabled
		}
	}
}

func bindExecGlobals(vm *goja.Runtime, req ExecRequest, sess *vmSession) {
	// Bind per-invocation vars global (always a fresh JS object so values never leak across session turns).
	if req.Vars != nil {
		_ = vm.Set("vars", toJSValue(vm, req.Vars))
	} else {
		_ = vm.Set("vars", vm.NewObject())
	}
	if len(req.Files) == 0 && sess != nil && sess.boundFilesGlobal {
		_ = vm.GlobalObject().Delete("files")
		sess.boundFilesGlobal = false
	}
}

func attachCommittedDiffs(sb *sandbox, res *ExecResult) {
	if len(sb.committedOnDisk) > 0 {
		edited, changes := sb.scanEditedFiles(true)
		res.EditedFiles = edited
		res.SyntaxWarnings = sb.syntaxWarnings
		metaLen := len(formatExecMeta(*res))
		remain := max(maxOutByteLimit-metaLen, 0)
		diagReserve := 0
		if len(res.SyntaxWarnings) > 0 || len(res.FailedChecks) > 0 || len(res.RunningJobs) > 0 {
			diagReserve = min(remain/3, 1500)
		}
		errBudget := remain
		if res.Error != "" && diagReserve > 0 {
			errBudget = remain - diagReserve
		}
		cacheOversizedError(res, sb.sessionID, sb.root, errBudget)
		remain -= len(renderExecErrorBudgeted(*res, errBudget))
		remain -= len(renderExecDiagnosticsBudgeted(*res, remain))
		if remain > 0 {
			res.Diffs = sb.formatScannedDiffs(changes, remain)
		}
	}
}

func stageRequestFiles(sb *sandbox, vm *goja.Runtime, sess *vmSession, req ExecRequest, cfg execConfig, start time.Time) *ExecResult {
	if len(req.Files) == 0 {
		return nil
	}
	// Stage optional top-level files map through the exact same workspace-jailed atomic/dryRun pipeline as fs.write.
	filePaths := slices.Sorted(maps.Keys(req.Files))
	for _, relPath := range filePaths {
		if valErr := validateFilesMapPath(relPath); valErr != nil {
			res := ExecResult{
				DryRun:      sb.dryRun,
				SessionId:   cfg.sessionID,
				DurationMs:  time.Since(start).Milliseconds(),
				Error:       fmt.Sprintf("files[%q]: %v", relPath, valErr),
				maxOut:      cfg.maxOut,
				resolvedCwd: sb.root,
			}
			return &res
		}
	}
	_ = vm.Set("files", toJSValue(vm, req.Files))
	if sess != nil {
		sess.boundFilesGlobal = true
	}
	for _, relPath := range filePaths {
		raw := req.Files[relPath]
		abs, rel, resolveErr := sb.resolvePath(relPath)
		var stageErr error
		if resolveErr != nil {
			stageErr = resolveErr
		} else if int64(len(raw)) > sb.ledger.remainingWriteBytes() {
			stageErr = writeQuotaExceededError()
		} else {
			data := []byte(raw)
			if allowErr := sb.checkWriteAllowedData(abs, rel, data); allowErr != nil {
				stageErr = allowErr
			} else if wErr := sb.stageWriteResolved(abs, rel, data, nil, false); wErr != nil {
				stageErr = wErr
			}
		}
		if stageErr != nil {
			rolledBack := sb.atomic && !sb.dryRun && len(sb.stagedOrder) > 0
			res := ExecResult{
				DryRun:               sb.dryRun,
				RolledBack:           rolledBack,
				CompletedBeforeError: sb.ledger.snapshotSteps(),
				SessionId:            cfg.sessionID,
				DurationMs:           time.Since(start).Milliseconds(),
				Error:                fmt.Sprintf("files[%q]: %v", relPath, stageErr),
				maxOut:               cfg.maxOut,
				resolvedCwd:          sb.root,
			}
			attachCommittedDiffs(sb, &res)
			return &res
		}
		sb.ledger.recordStep(fmt.Sprintf("files[%q]", rel))
	}
	return nil
}

func (sb *sandbox) jsModeHintContext() jsModeHintContext {
	np := getGlobalNetPolicy()
	return jsModeHintContext{
		readOnly:   sb.readOnly,
		allowShell: sb.allowShell,
		dryRun:     sb.dryRun,
		persistent: sb.session != nil,
		netEnabled: np != nil && np.Enabled,
	}
}

func finalizeExecResult(sb *sandbox, vm *goja.Runtime, code string, val goja.Value, runErr error, cfg execConfig, start time.Time) ExecResult {
	failedChecks := sb.ledger.formatFailedChecks()
	var runningJobs []JobSummary
	if !sb.readOnly && sb.allowShell {
		runningJobs = globalJobs.RunningSummaries(sb.sessionID, sb.root)
	}

	res := ExecResult{
		DryRun:        sb.dryRun,
		FailedChecks:  failedChecks,
		RunningJobs:   runningJobs,
		SessionId:     cfg.sessionID,
		maxOut:        cfg.maxOut,
		maxOutClamped: cfg.maxOutClamped,
		resolvedCwd:   sb.root,
	}

	committedOnly := false
	if runErr != nil {
		res.RolledBack = sb.atomic && !sb.dryRun && len(sb.stagedOrder) > 0 && !sb.rollbackFailed
		res.CompletedBeforeError = sb.ledger.snapshotSteps()
		res.Error = appendJSModeHint(code, runErr.Error(), sb.jsModeHintContext())
		committedOnly = true
	} else if commitErr := sb.commitStaged(); commitErr != nil {
		res.RolledBack = sb.atomic && !sb.dryRun && !isCommitRollbackFailed(commitErr) && !sb.rollbackFailed
		res.CompletedBeforeError = sb.ledger.snapshotSteps()
		res.Error = "atomic commit failed: " + commitErr.Error()
		committedOnly = true
	}

	var changes []editedFileChange
	if !committedOnly || len(sb.committedOnDisk) > 0 {
		edited, scanned := sb.scanEditedFiles(committedOnly)
		res.EditedFiles = edited
		res.SyntaxWarnings = sb.syntaxWarnings
		changes = scanned
	}
	var hasVal bool
	if res.Error == "" {
		var (
			unwrapped any
			pErr      string
		)
		if exportErr := tryGoja(vm, func() {
			unwrapped, pErr, hasVal = unwrapGojaPromiseResultWithVM(nil, val, sb.readOnly)
			if pErr == "" && hasVal {
				norm, normErr := normalizeExportedResultWithCtx(unwrapped, 0, sb.ctx)
				if normErr != nil {
					if errors.Is(sb.ctx.Err(), context.Canceled) {
						pErr = "request cancelled"
					} else {
						pErr = fmt.Sprintf("execution timeout exceeded (%dms; pass timeoutMs up to %d for slower builds/tests)", cfg.timeoutMs, maxTimeoutMs)
					}
					hasVal = false
					return
				}
				res.Result = norm
			}
		}); exportErr != nil {
			res.Result = nil
			hasVal = false
			res.Error = appendJSModeHint(code, exportErr.Error(), sb.jsModeHintContext())
		} else if pErr != "" {
			res.Result = nil
			hasVal = false
			res.Error = pErr
		}
	}

	res.DurationMs = time.Since(start).Milliseconds()

	// Priority 1 & 2: Reserve exact metadata footer + critical error & diagnostics first.
	metaBytes := execMetaLen(res, false)
	remain := max(maxOutByteLimit-metaBytes, 0)
	diagReserve := 0
	if len(res.SyntaxWarnings) > 0 || len(res.FailedChecks) > 0 || len(res.RunningJobs) > 0 {
		diagReserve = min(remain/3, 1500)
	}
	errBudget := remain
	if res.Error != "" && diagReserve > 0 {
		errBudget = remain - diagReserve
	}
	cacheOversizedError(&res, cfg.sessionID, sb.root, errBudget)
	errLen := len(renderExecErrorBudgeted(res, errBudget))
	remain -= errLen
	diagLen := len(renderExecDiagnosticsBudgeted(res, remain))
	remain -= diagLen

	// Reserve a modest diff floor when edits occurred so large stdout does not starve diff summaries.
	diffFloor := 0
	if sb.diffMode != "none" && len(changes) > 0 && remain > 0 {
		// Diffs will render, so writeExecMeta collapses EditedFiles to a compact file count.
		metaBytes = execMetaLen(res, true)
		remain = max(maxOutByteLimit-metaBytes-errLen-diagLen, 0)
		diffFloor = min(len(changes)*48+64, min(remain/3, 1500))
		diffFloor = min(diffFloor, remain)
	}

	// Finalize stdout with exact accounting on both non-truncated and truncated paths.
	hasResult := res.Error == "" && hasVal && res.Result != nil
	stdoutTotal := sb.out.TotalBytes()
	maxNonTruncStdout := min(cfg.maxOut, max(remain-diffFloor-1, 0))
	if stdoutTotal > maxNonTruncStdout {
		truncOverhead := stdoutTruncationNoticeMaxLen(stdoutTotal, cfg.maxOutClamped, cfg.sessionID, sb.root) + 1
		if hasResult {
			truncOverhead += len("[result omitted: stdout truncated]\n")
		}
		truncLimit := min(cfg.maxOut, max(remain-diffFloor-truncOverhead, 0))
		sb.out.SetLimit(truncLimit)
	}
	stdout, truncated, totalBytes, shownBytes, nextOffset, fullText := sb.out.Render()
	outputId := ""
	if truncated && fullText != "" {
		outputId = globalOutputCache.put(fullText, cfg.sessionID, sb.root)
	}
	res.Stdout = stdout
	res.Truncated = truncated
	res.TotalBytes = totalBytes
	res.ShownBytes = shownBytes
	res.OutputId = outputId
	res.NextOffset = nextOffset

	// Priority 3: Format diffs within exact remaining envelope budget.
	stdoutBlockLen := execStdoutBlockLen(res, remain)
	diffBudget := max(remain-stdoutBlockLen, 0)
	if len(changes) > 0 && sb.diffMode != "none" && diffBudget > 0 {
		res.Diffs = sb.formatScannedDiffs(changes, diffBudget)
	}

	if res.Error != "" {
		return res
	}

	// Priority 5: Memoize/cache inline result using exact remaining budget.
	if hasVal && res.Result != nil {
		diffsLen := execDiffsNaturalLen(res.Diffs)
		finalMetaBytes := len(formatExecMeta(res))
		tailReserved := diffsLen + diagLen + errLen + finalMetaBytes
		envelopeRemain := max(maxOutByteLimit-stdoutBlockLen-tailReserved, 0)
		cacheTruncatedInlineResultWithBudgets(&res, cfg.sessionID, sb.root, stdoutBlockLen, tailReserved, envelopeRemain)
	}
	return res
}

func serveOutputIDRequest(req ExecRequest, cfg execConfig, start time.Time) ExecResult {
	stickyCwd := globalSessionPool.peekCwd(cfg.sessionID, req.ReadOnly)
	absRoot, _, err := resolveExecWorkspaceRoot(req, stickyCwd)
	if err != nil {
		res := ExecResult{SessionId: cfg.sessionID, DurationMs: time.Since(start).Milliseconds(), Error: err.Error(), maxOut: cfg.maxOut}
		writeAuditRecord(req, cfg, nil, res)
		return res
	}
	res := serveCachedOutput(req, cfg, absRoot, start)
	writeAuditRecord(req, cfg, nil, res)
	return res
}

func compileAndStageExec(sb *sandbox, vm *goja.Runtime, sess *vmSession, budget *vmRegExpBudget, req ExecRequest, cfg execConfig, start time.Time) (*goja.Program, vmHardeningFlags, *ExecResult) {
	var (
		prog      *goja.Program
		hardening vmHardeningFlags
	)
	if cfg.hasCode {
		var lineOffset int
		var compileErr error
		prog, lineOffset, hardening, compileErr = compileScriptForSession(req.Code, budget, sess != nil)
		if compileErr != nil {
			res := ExecResult{
				DryRun:      sb.dryRun,
				SessionId:   cfg.sessionID,
				DurationMs:  time.Since(start).Milliseconds(),
				Error:       formatGojaSyntaxErrorForSession(req.Code, compileErr, lineOffset, sb.jsModeHintContext()),
				maxOut:      cfg.maxOut,
				resolvedCwd: sb.root,
			}
			writeAuditRecord(req, cfg, sb, res)
			return nil, 0, &res
		}
	}

	if stageRes := stageRequestFiles(sb, vm, sess, req, cfg, start); stageRes != nil {
		writeAuditRecord(req, cfg, sb, *stageRes)
		return nil, 0, stageRes
	}
	if editRes := stageRequestEdits(sb, req, cfg, start); editRes != nil {
		writeAuditRecord(req, cfg, sb, *editRes)
		return nil, 0, editRes
	}
	return prog, hardening, nil
}

var runCodeExecTestHook func(req ExecRequest)

func runCodeExec(req ExecRequest) (res ExecResult) {
	return runCodeExecWithContext(context.Background(), req)
}

func runCodeExecWithContext(parentCtx context.Context, req ExecRequest) (res ExecResult) {
	start := time.Now()
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	cfg, early := prepareExecConfig(req)
	if early != nil {
		return *early
	}
	if err := parentCtx.Err(); err != nil {
		msg := "request cancelled"
		if errors.Is(err, context.DeadlineExceeded) {
			msg = fmt.Sprintf("execution timeout exceeded (%dms; pass timeoutMs up to %d for slower builds/tests)", cfg.timeoutMs, maxTimeoutMs)
		}
		res := ExecResult{SessionId: cfg.sessionID, DurationMs: time.Since(start).Milliseconds(), Error: msg, maxOut: cfg.maxOut}
		writeAuditRecord(req, cfg, nil, res)
		return res
	}

	if cfg.hasOutputID {
		return serveOutputIDRequest(req, cfg, start)
	}

	var (
		sess           *vmSession
		absRoot        string
		configuredRoot string
		pinnedRoot     *safepath.Root
		err            error
	)
	if cfg.sessionID != "" {
		sess = globalSessionPool.acquire(cfg.sessionID, req.ReadOnly, req.ResetSession)
		sess.mu.Lock()
		defer sess.mu.Unlock()
		if err := parentCtx.Err(); err != nil {
			msg := "request cancelled"
			if errors.Is(err, context.DeadlineExceeded) {
				msg = fmt.Sprintf("execution timeout exceeded (%dms; pass timeoutMs up to %d for slower builds/tests)", cfg.timeoutMs, maxTimeoutMs)
			}
			res := ExecResult{SessionId: cfg.sessionID, DurationMs: time.Since(start).Milliseconds(), Error: msg, maxOut: cfg.maxOut}
			writeAuditRecord(req, cfg, nil, res)
			return res
		}
		absRoot, configuredRoot, pinnedRoot, err = resolveSessionPinnedWorkspaceRoot(req, sess)
		if err != nil {
			res := ExecResult{SessionId: cfg.sessionID, DurationMs: time.Since(start).Milliseconds(), Error: err.Error(), maxOut: cfg.maxOut, resolvedCwd: absRoot}
			writeAuditRecord(req, cfg, nil, res)
			return res
		}
	} else {
		absRoot, configuredRoot, err = resolveExecWorkspaceRoot(req, "")
		if err != nil {
			res := ExecResult{SessionId: cfg.sessionID, DurationMs: time.Since(start).Milliseconds(), Error: err.Error(), maxOut: cfg.maxOut}
			writeAuditRecord(req, cfg, nil, res)
			return res
		}
		pinnedRoot, err = safepath.OpenRoot(absRoot)
		if err != nil {
			res := ExecResult{SessionId: cfg.sessionID, DurationMs: time.Since(start).Milliseconds(), Error: fmt.Sprintf("invalid cwd: %v", err), maxOut: cfg.maxOut, resolvedCwd: absRoot}
			writeAuditRecord(req, cfg, nil, res)
			return res
		}
		defer func() { _ = pinnedRoot.Close() }()
	}

	ctx, cancel := context.WithTimeout(parentCtx, time.Duration(cfg.timeoutMs)*time.Millisecond)
	defer cancel()

	vm, budget, scratch, holder := prepareExecSessionVM(sess, configuredRoot, absRoot)
	if sess == nil {
		defer globalCleanVMPool.triggerRefill()
	}

	sb := newExecSandbox(req, cfg, absRoot, configuredRoot, pinnedRoot, ctx, scratch, sess)
	defer sb.cleanupTmpDir()
	if sess == nil {
		defer sb.closeZipCache()
	}
	defer func() {
		if sb.allowShell && (sb.shellExecuted || globalJobs.HasRunningJobs()) {
			sb.invalidateGlobalWorkspaceCommonDirCache()
		}
		if sess != nil && (sb.shellExecuted || globalJobs.HasRunningJobs()) {
			sess.clearPinnedRootLocked()
		}
	}()

	timeoutMsg := fmt.Sprintf("execution timeout exceeded (%dms; pass timeoutMs up to %d for slower builds/tests)", cfg.timeoutMs, maxTimeoutMs)
	budget.set(ctx, timeoutMsg)
	defer budget.clear()

	afterDone := make(chan struct{})
	stopInterrupt := context.AfterFunc(ctx, func() {
		defer close(afterDone)
		if err := ctx.Err(); err != nil {
			budget.markExpired()
			if errors.Is(err, context.DeadlineExceeded) {
				vm.Interrupt(timeoutMsg)
			} else {
				vm.Interrupt("request cancelled")
			}
		}
	})
	defer func() {
		if !stopInterrupt() {
			<-afterDone
		}
	}()

	holder.set(sb)
	defer holder.set(nil)

	defer func() {
		if r := recover(); r != nil {
			if sess != nil {
				// Reset after attachCommittedDiffs finishes so sb.pinnedRoot
				// (which aliases sess.pinnedRoot) stays open for disk diff reads.
				defer sess.resetLocked(globalSessionPool.createVMWithBudget, time.Now())
			}
			rolledBack := sb.atomic && !sb.dryRun && len(sb.stagedOrder) > 0 && !sb.rollbackFailed
			res = ExecResult{
				DryRun:               sb.dryRun,
				RolledBack:           rolledBack,
				CompletedBeforeError: sb.ledger.snapshotSteps(),
				SessionId:            cfg.sessionID,
				DurationMs:           time.Since(start).Milliseconds(),
				Error:                fmt.Sprintf("internal panic during execution: %v", r),
				maxOut:               cfg.maxOut,
				maxOutClamped:        cfg.maxOutClamped,
				resolvedCwd:          sb.root,
			}
			attachCommittedDiffs(sb, &res)
			writeAuditRecord(req, cfg, sb, res)
		}
	}()

	if runCodeExecTestHook != nil {
		runCodeExecTestHook(req)
	}

	bindExecHostAPIs(vm, sess, holder, sb)
	bindExecGlobals(vm, req, sess)

	prog, neededHardening, earlyRes := compileAndStageExec(sb, vm, sess, budget, req, cfg, start)
	if earlyRes != nil {
		return *earlyRes
	}

	var (
		val    goja.Value
		runErr error
	)
	if prog != nil {
		ensureHardening(vm, budget, neededHardening)
		val, runErr = vm.RunProgram(prog)
		if runErr == nil && ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				runErr = errors.New(timeoutMsg)
			} else {
				runErr = errors.New("request cancelled")
			}
		}
	}
	res = finalizeExecResult(sb, vm, req.Code, val, runErr, cfg, start)
	writeAuditRecord(req, cfg, sb, res)
	return res
}

func bindHostAPIs(vm *goja.Runtime, getSB func() *sandbox, readOnly bool, allowShell bool) goja.Value {
	dollarVal, _ := bindHostAPIsInternal(vm, getSB, readOnly, allowShell)
	return dollarVal
}

func bindHostAPIsInternal(vm *goja.Runtime, getSB func() *sandbox, readOnly bool, allowShell bool) (goja.Value, *lazyHostAPI) {
	bindConsoleAPIs(vm, getSB)
	bindSessionAPIs(vm, getSB)
	bindNetAPIs(vm, getSB, readOnly)
	_ = vm.Set("fs", buildFSAPI(vm, getSB, readOnly))
	_ = vm.Set("zip", buildZipAPI(vm, getSB))
	_ = vm.Set("git", buildGitAPI(vm, getSB))
	return bindShellAPIs(vm, getSB, readOnly, allowShell)
}
