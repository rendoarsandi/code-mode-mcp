package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"code-mode-mcp/internal/safepath"

	"github.com/dop251/goja"
)

const (
	defaultReadTimeoutMs = 15000
	defaultExecTimeoutMs = 90000
	maxTimeoutMs         = 300000
	defaultMaxOutByte    = 9000
	maxOutByteLimit      = 9600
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
	Code           string            `json:"code"`
	Vars           map[string]any    `json:"vars,omitempty"`
	Files          map[string]string `json:"files,omitempty"`
	Cwd            string            `json:"cwd"`
	FallbackCwd    string            `json:"-"`
	ConfiguredRoot string            `json:"-"`
	DryRun         bool              `json:"dryRun"`
	ReadOnly       bool              `json:"readOnly"`
	Atomic         *bool             `json:"atomic"`
	DiffMode       string            `json:"diffMode"`
	AllowShell     *bool             `json:"allowShell"`
	TimeoutMs      int               `json:"timeoutMs"`
	MaxOutByte     int               `json:"maxOutputBytes"`
	OutputId       string            `json:"outputId"`
	OutputOffset   int               `json:"outputOffset"`
	SessionId      string            `json:"sessionId"`
	ResetSession   bool              `json:"resetSession"`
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
}

type sandbox struct {
	root                       string
	realRoot                   string
	pinnedRoot                 *safepath.Root
	configuredRoot             string
	dryRun                     bool
	readOnly                   bool
	atomic                     bool
	diffMode                   string
	diffBytes                  int
	syntaxWarnings             []string
	allowShell                 bool
	shellExecuted              bool
	timeout                    time.Duration
	out                        *boundedBuffer
	originals                  map[string]origFileSnap
	originalOrder              []string
	absByRel                   map[string]string
	committedOnDisk            map[string]bool
	committedData              map[string][]byte
	committedDataDisabled      bool
	gitValidationCache         map[gitValidationCacheKey]globalGitValidationCacheEntry
	gitValidationCacheDisabled bool
	canonGitBoundarySrc        string
	canonGitBoundary           string
	staged                     map[string][]byte
	stagedOrder                []string
	stagedOrCommittedLayout    map[string]gitDirLayoutMask
	stagedCommonDirs           map[string]map[string][]byte
	committedCommonDirs        map[string]bool
	commonDirDiskCache         map[string]cachedCommonDirRead
	commonDirEntriesDiskCache  map[string]bool
	workspaceCommonDirs        *workspaceCommonDirCache
	workspaceCommonDirScanCap  int
	netDiffCache               map[string]cachedNetDiff
	tmpDir                     string
	ctx                        context.Context
	ledger                     *execLedger
	scratch                    *scratchConsole
	zipCache                   *zipArchiveCache
	dirCache                   safepath.CanonicalDirCache
	resolveHook                func()
	sessionID                  string
	session                    *vmSession
	auditMu                    sync.Mutex
	shellCommands              []string
	netRequests                []auditNetEvent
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

type jsOpts struct {
	obj *goja.Object
}

func (o jsOpts) get(key string) (goja.Value, bool) {
	if o.obj == nil {
		return nil, false
	}
	v := o.obj.Get(key)
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil, false
	}
	return v, true
}

func (o jsOpts) optString(key string) (string, bool) {
	v, ok := o.get(key)
	if !ok {
		return "", false
	}
	return v.String(), true
}

func (o jsOpts) optBool(key string) (bool, bool) {
	v, ok := o.get(key)
	if !ok {
		return false, false
	}
	return v.ToBoolean(), true
}

func (o jsOpts) optBoolDefined(key string) (bool, bool) {
	if o.obj == nil {
		return false, false
	}
	v := o.obj.Get(key)
	if v == nil || goja.IsUndefined(v) {
		return false, false
	}
	return v.ToBoolean(), true
}

func (o jsOpts) optInt(key string) (int, bool) {
	v, ok := o.get(key)
	if !ok {
		return 0, false
	}
	return int(v.ToInteger()), true
}

func (o jsOpts) optPosInt(key string) (int, bool) {
	v, ok := o.get(key)
	if !ok {
		return 0, false
	}
	if n := int(v.ToInteger()); n > 0 {
		return n, true
	}
	return 0, false
}

func (o jsOpts) optStringSlice(vm *goja.Runtime, ctx context.Context, key, fnSig string) ([]string, bool) {
	v, ok := o.get(key)
	if !ok {
		return nil, false
	}
	return extractStringSlice(vm, ctx, v, fnSig), true
}

func formatJSVal(v goja.Value) string {
	if v == nil || goja.IsUndefined(v) {
		return "undefined"
	}
	if goja.IsNull(v) {
		return "null"
	}
	exported := normalizeExportedResult(v.Export(), 0)
	switch val := exported.(type) {
	case string:
		return val
	case int64, float64, bool:
		return fmt.Sprint(val)
	default:
		return marshalCompactNoEscape(val)
	}
}

const (
	maxJSArrayLen     = 10000
	maxJSArrayInitCap = 64
	maxSHQuoteDepth   = 16
)

func jsArrayLength(vm *goja.Runtime, obj *goja.Object, maxLen int, fnSig string) int {
	lenVal := obj.Get("length")
	if lenVal == nil || goja.IsUndefined(lenVal) || goja.IsNull(lenVal) {
		panic(vm.NewTypeError(fmt.Sprintf("%s: invalid array length", fnSig)))
	}
	f := lenVal.ToFloat()
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || math.Trunc(f) != f {
		panic(vm.NewTypeError(fmt.Sprintf("%s: invalid array length %v", fnSig, f)))
	}
	if f > float64(maxLen) {
		panic(vm.NewTypeError(fmt.Sprintf("%s: array length %.0f exceeds maximum of %d", fnSig, f, maxLen)))
	}
	return int(f)
}

func boundedSliceCap(n int) int {
	if n <= 0 {
		return 0
	}
	if n > maxJSArrayInitCap {
		return maxJSArrayInitCap
	}
	return n
}

func checkJSLoopCtx(vm *goja.Runtime, ctx context.Context, i int) {
	if ctx != nil && i&255 == 0 {
		if err := ctx.Err(); err != nil {
			panic(vm.NewGoError(err))
		}
	}
}

type jsStringArrayMode uint8

const (
	jsArraySkipNull jsStringArrayMode = iota
	jsArrayTrimSkipBlank
	jsArrayKeepEmpty
)

func extractJSStringArray(vm *goja.Runtime, ctx context.Context, obj *goja.Object, fnSig string, mode jsStringArrayMode) []string {
	n := jsArrayLength(vm, obj, maxJSArrayLen, fnSig)
	out := make([]string, 0, boundedSliceCap(n))
	for i := range n {
		checkJSLoopCtx(vm, ctx, i)
		item := obj.Get(strconv.Itoa(i))
		if item == nil || goja.IsUndefined(item) || goja.IsNull(item) {
			if mode == jsArrayKeepEmpty {
				out = append(out, "")
			}
			continue
		}
		s := item.String()
		if mode == jsArrayTrimSkipBlank {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
		}
		out = append(out, s)
	}
	return out
}

func extractStringSlice(vm *goja.Runtime, ctx context.Context, v goja.Value, fnSig string) []string {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil
	}
	if obj, ok := v.(*goja.Object); ok {
		if obj.ClassName() == "Array" {
			return extractJSStringArray(vm, ctx, obj, fnSig, jsArraySkipNull)
		}
		return nil
	}
	if s, ok := v.Export().(string); ok && s != "" {
		return []string{s}
	}
	return nil
}

func parseRegexArg(vm *goja.Runtime, arg0 goja.Value, fnSig string) (string, *regexp.Regexp) {
	if arg0 == nil || goja.IsUndefined(arg0) || goja.IsNull(arg0) {
		panic(vm.NewTypeError(fnSig + " requires a string or RegExp as argument 1"))
	}
	var rawPattern string
	if obj, ok := arg0.(*goja.Object); ok {
		if obj.ClassName() == "RegExp" {
			src := obj.Get("source").String()
			flags := ""
			if fv := obj.Get("flags"); fv != nil && !goja.IsUndefined(fv) {
				flags = fv.String()
			}
			prefix := ""
			if strings.Contains(flags, "i") {
				prefix += "i"
			}
			if strings.Contains(flags, "m") {
				prefix += "m"
			}
			if prefix != "" {
				rawPattern = "(?" + prefix + ")" + src
			} else {
				rawPattern = src
			}
		} else {
			panic(vm.NewTypeError(fnSig + ": first argument must be a string or RegExp"))
		}
	} else if _, ok := arg0.Export().(string); ok {
		rawPattern = arg0.String()
	} else {
		panic(vm.NewTypeError(fnSig + ": first argument must be a string or RegExp"))
	}
	re, err := regexp.Compile(rawPattern)
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("%s invalid regex %q: %w", fnSig, rawPattern, err)))
	}
	return rawPattern, re
}

func toJSArrayWithProps[T any](vm *goja.Runtime, items []T, props map[string]any) goja.Value {
	var arr *goja.Object
	if len(items) == 0 {
		arr = vm.NewArray()
	} else {
		vals := make([]any, len(items))
		for i, item := range items {
			vals[i] = item
		}
		arr = vm.NewArray(vals...)
	}
	for k, v := range props {
		_ = arr.DefineDataProperty(k, vm.ToValue(v), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	}
	return arr
}

func formatCallerSnippet(line string) string {
	snip := strings.TrimSpace(line)
	if len(snip) > 160 {
		return snip[:160] + "..."
	}
	return snip
}

func flattenSearchResults[T any](perFile [][]T, maxCount int) ([]T, bool) {
	results := make([]T, 0, boundedSliceCap(maxCount))
	for _, batch := range perFile {
		for _, item := range batch {
			if len(results) >= maxCount {
				return results, true
			}
			results = append(results, item)
		}
	}
	return results, false
}

// checkSwappedGrepArgs catches swapped (filePath, regex) arguments instead of silently returning [].
func checkSwappedGrepArgs(vm *goja.Runtime, sb *sandbox, opts searchCallOpts, entries []walkedFile, rawPattern, fnName, sig string) {
	if opts.hasGlobArg && len(entries) == 0 {
		if abs0, _, rerr := sb.resolvePath(rawPattern); rerr == nil {
			if _, serr := os.Stat(abs0); serr == nil {
				panic(vm.NewTypeError(fmt.Sprintf("%s: globPattern %q matched 0 files, while first arg %q is an existing path — arguments look swapped; signature is %s", fnName, opts.globPat, rawPattern, sig)))
			}
		}
	}
}

type searchCallOpts struct {
	globPat     string
	hasGlobArg  bool
	maxCount    int
	maxLines    int
	includeText bool
	ignore      []string
}

func parseSearchCallOpts(vm *goja.Runtime, ctx context.Context, args []goja.Value, sig string, defaultMax int, maxKeys ...string) searchCallOpts {
	res := searchCallOpts{
		globPat:  "**/*",
		maxCount: defaultMax,
		maxLines: 200,
	}
	applyObj := func(obj *goja.Object) {
		o := jsOpts{obj}
		if gv, ok := o.get("glob"); ok {
			if _, isObj := gv.(*goja.Object); !isObj {
				if s, ok := gv.Export().(string); ok && s != "" {
					res.globPat = s
					res.hasGlobArg = true
				}
			}
		} else if pv, ok := o.get("pattern"); ok {
			if _, isObj := pv.(*goja.Object); !isObj {
				if s, ok := pv.Export().(string); ok && s != "" {
					res.globPat = s
					res.hasGlobArg = true
				}
			}
		}
		for _, k := range maxKeys {
			if n, ok := o.optPosInt(k); ok {
				res.maxCount = n
				break
			}
		}
		if n, ok := o.optPosInt("maxLines"); ok {
			res.maxLines = n
		}
		if b, ok := o.optBool("includeText"); ok {
			res.includeText = b
		}
		if ig, ok := o.optStringSlice(vm, ctx, "ignore", sig); ok {
			res.ignore = ig
		}
	}

	if len(args) >= 2 && !goja.IsUndefined(args[1]) && !goja.IsNull(args[1]) {
		arg1 := args[1]
		if obj, ok := arg1.(*goja.Object); ok {
			if obj.ClassName() != "RegExp" {
				applyObj(obj)
			} else {
				panic(vm.NewTypeError(sig + ": second argument must be a glob string, options object, or max count"))
			}
		} else {
			switch exp := arg1.Export().(type) {
			case string:
				if exp != "" {
					res.globPat = exp
					res.hasGlobArg = true
				}
			case int64, float64, int:
				if n := int(arg1.ToInteger()); n > 0 {
					res.maxCount = n
				}
			default:
				panic(vm.NewTypeError(sig + ": second argument must be a glob string, options object, or max count"))
			}
		}
	}
	if len(args) >= 3 && !goja.IsUndefined(args[2]) && !goja.IsNull(args[2]) {
		arg2 := args[2]
		if obj, ok := arg2.(*goja.Object); ok {
			applyObj(obj)
		} else if n := int(arg2.ToInteger()); n > 0 {
			res.maxCount = n
		}
	}
	return res
}

func (sb *sandbox) readEntryForScan(entry walkedFile, scratch []byte, skippedLarge *atomic.Int64) ([]byte, []byte, bool, error) {
	abs := entry.abs
	if !entry.verified || abs == "" {
		var err error
		abs, _, err = sb.resolvePath(entry.rel)
		if err != nil {
			return nil, scratch, false, nil
		}
	}
	if stagedData, ok := sb.staged[abs]; ok {
		if int64(len(stagedData)) > maxScanFileBytes {
			skippedLarge.Add(1)
			return nil, scratch, false, nil
		}
		if bytes.IndexByte(stagedData, 0) != -1 {
			return nil, scratch, false, nil
		}
		return stagedData, scratch, true, nil
	}
	data, _, isBinary, err := sb.readDiskFileForScanInto(abs, scratch, maxScanFileBytes)
	scratch = data
	if err != nil {
		if errors.Is(err, errFileTooLarge) {
			skippedLarge.Add(1)
		} else if errors.Is(err, errReadQuotaExceeded) {
			return nil, scratch, false, err
		}
		return nil, scratch, false, nil
	}
	if isBinary {
		return nil, scratch, false, nil
	}
	return data, scratch, true, nil
}

func (sb *sandbox) scanEntriesParallel(entries []walkedFile, maxCount int, fn func(idx int, rel string, data []byte) int) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}

	var skippedLarge atomic.Int64
	err := runParallelScan(sb.ctx, len(entries), maxCount, func(idx int, scratch []byte) (int, []byte, error) {
		data, nextScratch, ok, stopErr := sb.readEntryForScan(entries[idx], scratch, &skippedLarge)
		if !ok || stopErr != nil {
			return 0, nextScratch, stopErr
		}
		return fn(idx, entries[idx].rel, data), nextScratch, nil
	})
	return int(skippedLarge.Load()), err
}

func (sb *sandbox) scanEntriesParallelUntil(entries []walkedFile, fn func(idx int, rel string, data []byte), onWaveComplete func(start, end int) bool) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}

	var skippedLarge atomic.Int64
	err := runParallelScanUntil(sb.ctx, len(entries), func(idx int, scratch []byte) ([]byte, error) {
		data, nextScratch, ok, stopErr := sb.readEntryForScan(entries[idx], scratch, &skippedLarge)
		if !ok || stopErr != nil {
			return nextScratch, stopErr
		}
		fn(idx, entries[idx].rel, data)
		return nextScratch, nil
	}, onWaveComplete)
	return int(skippedLarge.Load()), err
}

func extractBaseSymbolName(query string) string {
	s := strings.TrimSpace(query)
	if strings.HasPrefix(s, "(") {
		if idx := strings.LastIndex(s, ")."); idx >= 0 && idx+2 < len(s) {
			return strings.TrimSpace(s[idx+2:])
		}
	}
	prefix := s
	if p := strings.IndexByte(prefix, '('); p >= 0 {
		prefix = prefix[:p]
	}
	if idx := strings.LastIndexByte(prefix, '.'); idx >= 0 && idx+1 < len(s) {
		s = s[idx+1:]
	}
	return strings.TrimSpace(s)
}

func resolveCanonicalDir(dir string) (string, error) {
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

func resolveActiveConfiguredRoot(req ExecRequest) (string, error) {
	raw := strings.TrimSpace(req.ConfiguredRoot)
	if raw == "" {
		raw = strings.TrimSpace(getConfiguredRoot())
	}
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("CODE_MODE_CWD"))
	}
	if raw == "" {
		return "", nil
	}
	return resolveCanonicalDir(raw)
}

var (
	syntaxLineColRe   = regexp.MustCompile(`Line (\d+):(\d+)`)
	syntaxAtLineColRe = regexp.MustCompile(`at [^:\s]*:(\d+):(\d+)`)
)

func toJSValue(vm *goja.Runtime, v any) goja.Value {
	switch x := v.(type) {
	case nil:
		return goja.Null()
	case map[string]any:
		obj := vm.NewObject()
		for k, val := range x {
			_ = obj.Set(k, toJSValue(vm, val))
		}
		return obj
	case map[string]string:
		obj := vm.NewObject()
		for k, val := range x {
			_ = obj.Set(k, val)
		}
		return obj
	case []any:
		if len(x) == 0 {
			return vm.NewArray()
		}
		vals := make([]any, len(x))
		for i, item := range x {
			vals[i] = toJSValue(vm, item)
		}
		return vm.NewArray(vals...)
	case []string:
		if len(x) == 0 {
			return vm.NewArray()
		}
		vals := make([]any, len(x))
		for i, item := range x {
			vals[i] = item
		}
		return vm.NewArray(vals...)
	default:
		return vm.ToValue(v)
	}
}

func extractSyntaxErrorLocation(err error, errText string) (line, col int, ok bool) {
	var cse *goja.CompilerSyntaxError
	if errors.As(err, &cse) && cse.File != nil {
		pos := cse.File.Position(cse.Offset)
		if pos.Line > 0 {
			return pos.Line, pos.Column, true
		}
	}
	for _, re := range []*regexp.Regexp{syntaxLineColRe, syntaxAtLineColRe} {
		if m := re.FindStringSubmatch(errText); len(m) == 3 {
			l, errL := strconv.Atoi(m[1])
			c, errC := strconv.Atoi(m[2])
			if errL == nil && errC == nil && l > 0 {
				return l, c, true
			}
		}
	}
	return 0, 0, false
}

func formatSyntaxErrorSnippet(code string, line, col int) string {
	if line < 1 || code == "" {
		return ""
	}
	norm := strings.ReplaceAll(code, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	lines := strings.Split(norm, "\n")
	if len(lines) == 0 {
		return ""
	}

	errLine := line
	pastEOF := false
	if errLine > len(lines) {
		errLine = len(lines)
		pastEOF = true
	}

	startLine := max(1, errLine-1)
	if len(lines) >= 3 && (pastEOF || (errLine == len(lines) && strings.TrimSpace(lines[errLine-1]) == "")) {
		startLine = max(1, errLine-2)
	}
	endLine := min(len(lines), errLine+1)
	width := len(strconv.Itoa(endLine))

	const maxDisplayRunes = 160
	var b strings.Builder
	for ln := startLine; ln <= endLine; ln++ {
		rawRunes := []rune(lines[ln-1])
		if ln != errLine {
			display := string(rawRunes)
			if len(rawRunes) > maxDisplayRunes {
				display = string(rawRunes[:maxDisplayRunes]) + "..."
			}
			fmt.Fprintf(&b, "  %*d | %s\n", width, ln, display)
			continue
		}

		displayRunes := rawRunes
		caretCol := col
		if len(rawRunes) > maxDisplayRunes {
			c := min(max(col, 1), len(rawRunes)+1)
			winStart := max(0, c-1-60)
			winEnd := min(len(rawRunes), winStart+maxDisplayRunes)
			if winEnd == len(rawRunes) {
				winStart = max(0, winEnd-maxDisplayRunes)
			}
			prefixDots := ""
			if winStart > 0 {
				prefixDots = "..."
			}
			suffixDots := ""
			if winEnd < len(rawRunes) {
				suffixDots = "..."
			}
			displayRunes = []rune(prefixDots + string(rawRunes[winStart:winEnd]) + suffixDots)
			if col >= 1 {
				caretCol = col - winStart + len(prefixDots)
			}
		}

		fmt.Fprintf(&b, "> %*d | %s\n", width, ln, string(displayRunes))
		if !pastEOF && caretCol >= 1 {
			caretIdx := min(max(caretCol-1, 0), len(displayRunes))
			var caret strings.Builder
			for i := range caretIdx {
				if displayRunes[i] == '\t' {
					caret.WriteByte('\t')
				} else {
					caret.WriteByte(' ')
				}
			}
			caret.WriteByte('^')
			fmt.Fprintf(&b, "  %*s | %s\n", width, "", caret.String())
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatGojaSyntaxErrorForSession(code string, err error, lineOffset int, readOnly, persistent bool) string {
	errText := err.Error()
	if line, col, ok := extractSyntaxErrorLocation(err, errText); ok {
		userLine := max(line-lineOffset, 1)
		if lineOffset > 0 && userLine != line {
			errText = strings.Replace(errText, fmt.Sprintf("Line %d:%d", line, col), fmt.Sprintf("Line %d:%d", userLine, col), 1)
			errText = strings.Replace(errText, fmt.Sprintf(":%d:%d", line, col), fmt.Sprintf(":%d:%d", userLine, col), 1)
		}
		if snip := formatSyntaxErrorSnippet(code, userLine, col); snip != "" {
			errText += "\n" + snip
		}
	}
	errText = appendJSModeHint(code, errText, readOnly, persistent)
	return errText
}

func compileScript(code string) (prog *goja.Program, lineOffset int, err error) {
	prog, err = goja.Compile("", code, false)
	if err != nil && strings.Contains(err.Error(), "Illegal return statement") {
		prog, err = goja.Compile("", "(function(){\n"+code+"\n})()", false)
		return prog, 1, err
	}
	return prog, 0, err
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

func prepareExecConfig(req ExecRequest, start time.Time) (execConfig, *ExecResult) {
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

	hasCode := strings.TrimSpace(req.Code) != ""
	if !hasOutputID && !hasCode && len(req.Files) == 0 {
		msg := "code or files is required (or pass outputId to read a cached chunk)"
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
		if wd, err := os.Getwd(); err == nil {
			root = wd
		}
	}
	if root != "" && !filepath.IsAbs(root) && configuredRoot != "" {
		root = filepath.Join(configuredRoot, root)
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

func prepareExecSessionVM(sess *vmSession, configuredRoot, absRoot string) (*goja.Runtime, *scratchConsole, *sandboxHolder) {
	if sess != nil {
		if configuredRoot == "" || safepath.IsWithinRoot(configuredRoot, absRoot) {
			sess.setCwd(absRoot)
		}
		sess.lastUsed = time.Now()
		sess.evalCount++
		vm := sess.vm
		vm.ClearInterrupt()
		if sess.holder == nil {
			sess.holder = &sandboxHolder{}
		}
		return vm, sess.scratch, sess.holder
	}
	return newConfiguredVM(), newScratchConsole(defaultScratchMaxLines), &sandboxHolder{}
}

func newExecSandbox(req ExecRequest, cfg execConfig, absRoot, configuredRoot string, pinnedRoot *safepath.Root, ctx context.Context, scratch *scratchConsole, sess *vmSession) *sandbox {
	sb := &sandbox{
		root:            absRoot,
		realRoot:        absRoot,
		pinnedRoot:      pinnedRoot,
		configuredRoot:  configuredRoot,
		dryRun:          req.DryRun,
		readOnly:        req.ReadOnly,
		atomic:          cfg.atomic,
		diffMode:        normalizeDiffMode(req.DiffMode, req.DryRun),
		allowShell:      cfg.allowShell,
		timeout:         time.Duration(cfg.timeoutMs) * time.Millisecond,
		out:             &boundedBuffer{limit: cfg.maxOut},
		originals:       make(map[string]origFileSnap),
		absByRel:        make(map[string]string),
		committedOnDisk: make(map[string]bool),
		committedData:   make(map[string][]byte),
		staged:          make(map[string][]byte),
		netDiffCache:    make(map[string]cachedNetDiff),
		ctx:             ctx,
		ledger:          newExecLedger(),
		scratch:         scratch,
		sessionID:       cfg.sessionID,
		session:         sess,
	}
	if globalJobs.HasRunningJobs() {
		sb.dirCache.Disable()
	}
	return sb
}

func bindExecHostAPIs(vm *goja.Runtime, sess *vmSession, holder *sandboxHolder, sb *sandbox) {
	netEnabled := false
	if np := getGlobalNetPolicy(); np != nil && np.Enabled {
		netEnabled = true
	}
	if sess == nil {
		bindHostAPIs(vm, func() *sandbox { return holder.require(vm) }, sb.readOnly, sb.allowShell)
	} else if !sess.hostAPIsBound || sess.boundReadOnly != sb.readOnly {
		sess.dollarFn = bindHostAPIs(vm, func() *sandbox { return holder.require(vm) }, sb.readOnly, sb.allowShell)
		sess.hostAPIsBound = true
		sess.boundReadOnly = sb.readOnly
		sess.boundAllowShell = sb.allowShell
		sess.boundNetEnabled = netEnabled
	} else {
		if !sb.readOnly && sess.boundAllowShell != sb.allowShell {
			if sb.allowShell {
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
		edited, diffs := sb.computeNetDiffs(true)
		res.EditedFiles = edited
		res.Diffs = diffs
		res.SyntaxWarnings = sb.syntaxWarnings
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
		data := []byte(req.Files[relPath])
		abs, rel, resolveErr := sb.resolvePath(relPath)
		var stageErr error
		if resolveErr != nil {
			stageErr = resolveErr
		} else if allowErr := sb.checkWriteAllowedData(abs, rel, data); allowErr != nil {
			stageErr = allowErr
		} else if wErr := sb.stageWriteResolved(abs, rel, data, nil, false); wErr != nil {
			stageErr = wErr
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

func finalizeExecResult(sb *sandbox, code string, val goja.Value, runErr error, cfg execConfig, start time.Time) ExecResult {
	stdout, truncated, totalBytes, shownBytes, nextOffset, fullText := sb.out.Render()
	outputId := ""
	if truncated && fullText != "" {
		outputId = globalOutputCache.put(fullText, cfg.sessionID, sb.root)
	}
	failedChecks := sb.ledger.formatFailedChecks()
	var runningJobs []JobSummary
	if !sb.readOnly && sb.allowShell {
		runningJobs = globalJobs.RunningSummaries()
	}

	res := ExecResult{
		Stdout:       stdout,
		Truncated:    truncated,
		TotalBytes:   totalBytes,
		ShownBytes:   shownBytes,
		OutputId:     outputId,
		NextOffset:   nextOffset,
		DryRun:       sb.dryRun,
		FailedChecks: failedChecks,
		RunningJobs:  runningJobs,
		SessionId:    cfg.sessionID,
		maxOut:        cfg.maxOut,
		maxOutClamped: cfg.maxOutClamped,
		resolvedCwd:   sb.root,
	}

	if runErr != nil {
		errText := appendJSModeHint(code, runErr.Error(), sb.readOnly, sb.session != nil)
		res.RolledBack = sb.atomic && !sb.dryRun && len(sb.stagedOrder) > 0
		res.CompletedBeforeError = sb.ledger.snapshotSteps()
		res.DurationMs = time.Since(start).Milliseconds()
		res.Error = errText
		attachCommittedDiffs(sb, &res)
		return res
	}

	if commitErr := sb.commitStaged(); commitErr != nil {
		res.CompletedBeforeError = sb.ledger.snapshotSteps()
		res.DurationMs = time.Since(start).Milliseconds()
		res.Error = "atomic commit failed: " + commitErr.Error()
		return res
	}

	edited, diffs := sb.computeNetDiffs(false)
	res.EditedFiles = edited
	res.Diffs = diffs
	res.SyntaxWarnings = sb.syntaxWarnings
	res.DurationMs = time.Since(start).Milliseconds()
	if unwrapped, pErr, hasVal := unwrapGojaPromiseResult(val, sb.readOnly); pErr != "" {
		res.Error = pErr
	} else if hasVal {
		res.Result = normalizeExportedResult(unwrapped, 0)
	}
	return res
}

func runCodeExec(req ExecRequest) ExecResult {
	start := time.Now()
	cfg, early := prepareExecConfig(req, start)
	if early != nil {
		return *early
	}

	if cfg.hasOutputID {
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

	var sess *vmSession
	var stickyCwd string
	if cfg.sessionID != "" {
		sess = globalSessionPool.acquire(cfg.sessionID, req.ReadOnly, req.ResetSession)
		sess.mu.Lock()
		defer sess.mu.Unlock()
		stickyCwd = sess.cwd
	}

	absRoot, configuredRoot, err := resolveExecWorkspaceRoot(req, stickyCwd)
	if err != nil {
		res := ExecResult{SessionId: cfg.sessionID, DurationMs: time.Since(start).Milliseconds(), Error: err.Error(), maxOut: cfg.maxOut}
		writeAuditRecord(req, cfg, nil, res)
		return res
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.timeoutMs)*time.Millisecond)
	defer cancel()

	vm, scratch, holder := prepareExecSessionVM(sess, configuredRoot, absRoot)

	var pinnedRoot *safepath.Root
	if !req.ReadOnly {
		pinnedRoot, err = safepath.OpenRoot(absRoot)
		if err != nil {
			res := ExecResult{SessionId: cfg.sessionID, DurationMs: time.Since(start).Milliseconds(), Error: fmt.Sprintf("invalid cwd: %v", err), maxOut: cfg.maxOut, resolvedCwd: absRoot}
			writeAuditRecord(req, cfg, nil, res)
			return res
		}
		defer func() { _ = pinnedRoot.Close() }()
	}

	sb := newExecSandbox(req, cfg, absRoot, configuredRoot, pinnedRoot, ctx, scratch, sess)
	defer sb.cleanupTmpDir()
	defer sb.closeZipCache()
	defer func() {
		if sb.allowShell && (sb.shellExecuted || globalJobs.HasRunningJobs()) {
			sb.invalidateGlobalWorkspaceCommonDirCache()
			sb.invalidateGlobalGitValidationCache()
		}
	}()

	timer := time.AfterFunc(sb.timeout, func() {
		vm.Interrupt(fmt.Sprintf("execution timeout exceeded (%dms; pass timeoutMs up to %d for slower builds/tests)", cfg.timeoutMs, maxTimeoutMs))
	})
	defer timer.Stop()

	holder.set(sb)
	defer holder.set(nil)
	bindExecHostAPIs(vm, sess, holder, sb)
	bindExecGlobals(vm, req, sess)

	var prog *goja.Program
	if cfg.hasCode {
		var lineOffset int
		var compileErr error
		prog, lineOffset, compileErr = compileScript(req.Code)
		if compileErr != nil {
			res := ExecResult{
				DryRun:      sb.dryRun,
				SessionId:   cfg.sessionID,
				DurationMs:  time.Since(start).Milliseconds(),
				Error:       formatGojaSyntaxErrorForSession(req.Code, compileErr, lineOffset, sb.readOnly, sess != nil),
				maxOut:      cfg.maxOut,
				resolvedCwd: absRoot,
			}
			writeAuditRecord(req, cfg, sb, res)
			return res
		}
	}

	if stageRes := stageRequestFiles(sb, vm, sess, req, cfg, start); stageRes != nil {
		writeAuditRecord(req, cfg, sb, *stageRes)
		return *stageRes
	}

	var (
		val    goja.Value
		runErr error
	)
	if prog != nil {
		val, runErr = vm.RunProgram(prog)
	}
	res := finalizeExecResult(sb, req.Code, val, runErr, cfg, start)
	writeAuditRecord(req, cfg, sb, res)
	return res
}

func bindHostAPIs(vm *goja.Runtime, getSB func() *sandbox, readOnly bool, allowShell bool) goja.Value {
	bindConsoleAPIs(vm, getSB)
	bindSessionAPIs(vm, getSB)
	bindNetAPIs(vm, getSB, readOnly)
	_ = vm.Set("fs", buildFSAPI(vm, getSB, readOnly))
	_ = vm.Set("zip", buildZipAPI(vm, getSB))
	_ = vm.Set("git", buildGitAPI(vm, getSB))
	return bindShellAPIs(vm, getSB, readOnly, allowShell)
}
