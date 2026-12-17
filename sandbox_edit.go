package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"code-mode-mcp/internal/safepath"

	"github.com/dop251/goja"
)

type origFileSnap struct {
	existed bool
	data    []byte
}

type cachedNetDiff struct {
	rel         string
	postBytes   []byte
	added       int
	removed     int
	hasCounts   bool
	compactDiff string
	hasCompact  bool
	fullDiff    string
	hasFull     bool
}

func (s *sandbox) recordOriginal(abs, rel string) error {
	if _, exists := s.originals[abs]; exists {
		return nil
	}
	data, err := s.readDiskFileBounded(abs)
	if err == nil {
		s.originals[abs] = origFileSnap{existed: true, data: data}
	} else if errors.Is(err, os.ErrNotExist) {
		s.originals[abs] = origFileSnap{existed: false}
	} else {
		return err
	}
	s.originalOrder = append(s.originalOrder, rel)
	s.absByRel[rel] = abs
	return nil
}

func (s *sandbox) checkWriteAllowed(abs, rel string) error {
	return s.checkWriteAllowedData(abs, rel, nil)
}

func (s *sandbox) checkWriteAllowedData(abs, rel string, pendingData []byte) error {
	if s.readOnly {
		return errors.New("write operations are disabled in read-only mode (code_read)")
	}
	if !s.allowShell && (isGitMetadataPath(rel) || isGitMetadataPath(abs) || s.isBareGitMetadataWriteWithData(abs, pendingData)) {
		display := rel
		if display == "" || (!isGitMetadataPath(rel) && isGitMetadataPath(abs) && abs != "") {
			display = abs
		}
		return fmt.Errorf("writing to %q is blocked when shell execution is disabled (allowShell=false)", display)
	}
	return nil
}

func (s *sandbox) invalidateDirCachePath(path string) {
	s.dirCache.Invalidate(path)
}

func (s *sandbox) invalidateCommittedData() {
	s.committedData = nil
	s.gitValidationCache = nil
	s.invalidateGlobalGitValidationCache()
	s.closeZipCache()
	s.dirCache.Clear()
}

func (s *sandbox) disableCommittedData() {
	s.committedDataDisabled = true
	s.committedData = nil
	s.gitValidationCacheDisabled = true
	s.gitValidationCache = nil
	s.invalidateGlobalGitValidationCache()
	s.closeZipCache()
	s.dirCache.Disable()
}

func (s *sandbox) writeContainedFile(abs string, data []byte) error {
	resolvedAbs, resolvedRel, err := s.resolvePath(abs)
	if err != nil {
		return err
	}
	if err := s.checkWriteAllowedData(resolvedAbs, resolvedRel, data); err != nil {
		return err
	}
	return s.writeResolvedFile(resolvedAbs, data)
}

func (s *sandbox) invalidateGitValidationForWrittenPath(resolvedAbs string, data []byte, lstatChecked, isSymlink bool) {
	if s.gitValidationCache == nil && globalGitValidation.isEmpty() {
		return
	}
	cp := filepath.Clean(resolvedAbs)
	if !lstatChecked {
		info, err := os.Lstat(cp)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			isSymlink = true
		}
	}
	if isSymlink || isGitMetadataPath(cp) || s.isBareGitMetadataWriteWithData(cp, data) {
		s.gitValidationCache = nil
		if isSymlink {
			s.invalidateGlobalGitValidationCache(filepath.Dir(cp), cp)
		} else {
			s.invalidateGlobalGitValidationCacheCanonical(filepath.Dir(cp))
		}
		return
	}
	if s.gitValidationCache != nil {
		for k, entry := range s.gitValidationCache {
			if entry.fingerprint == nil || entry.fingerprint.overflow || entry.fingerprint.tracksPath(cp) {
				delete(s.gitValidationCache, k)
			}
		}
		if len(s.gitValidationCache) == 0 {
			s.gitValidationCache = nil
		}
	}
	if globalGitValidation.invalidatePath(cp) {
		s.gitValidationCache = nil
	}
}

func (s *sandbox) afterWriteResolvedFile(resolvedAbs string, data []byte) {
	lstatChecked, isSymlink := s.invalidateCommonDirCacheForPath(resolvedAbs)
	s.invalidateZipCachePath(resolvedAbs)
	s.invalidateGitValidationForWrittenPath(resolvedAbs, data, lstatChecked, isSymlink)
}

func (s *sandbox) canonicalRoot() (string, error) {
	if s.realRoot != "" {
		return s.realRoot, nil
	}
	realRoot, err := filepath.EvalSymlinks(s.root)
	if err != nil {
		return "", fmt.Errorf("failed to resolve workspace root %q: %w", s.root, err)
	}
	return realRoot, nil
}

func (s *sandbox) writeResolvedFile(resolvedAbs string, data []byte) error {
	var (
		createdParents bool
		err            error
	)
	if s.pinnedRoot != nil {
		createdParents, err = s.pinnedRoot.WriteRegularFile(resolvedAbs, data, 0644)
	} else {
		realRoot, rerr := s.canonicalRoot()
		if rerr != nil {
			return rerr
		}
		createdParents, err = safepath.WriteRegularFileContained(realRoot, resolvedAbs, data, 0644)
	}
	if createdParents {
		s.invalidateDirCachePath(filepath.Dir(resolvedAbs))
	}
	if err != nil {
		return err
	}
	s.afterWriteResolvedFile(resolvedAbs, data)
	return nil
}

func (s *sandbox) removeResolvedFile(resolvedAbs string) error {
	if s.pinnedRoot != nil {
		return s.pinnedRoot.RemoveFile(resolvedAbs)
	}
	realRoot, err := s.canonicalRoot()
	if err != nil {
		return err
	}
	return safepath.RemoveFileContained(realRoot, resolvedAbs)
}

// stageWriteResolved stages or writes a file whose path was already resolved and
// checked for write permission in the current synchronous host call.
// When hasOrig is true, origData is stored directly as the original snapshot if
// abs has not been recorded yet, avoiding a redundant disk read and copy.
// Callers must pass a fresh, unmutated data slice.
func (s *sandbox) stageWriteResolved(abs, rel string, data []byte, origData []byte, hasOrig bool) error {
	if _, exists := s.originals[abs]; !exists {
		if hasOrig {
			s.originals[abs] = origFileSnap{existed: true, data: origData}
			s.originalOrder = append(s.originalOrder, rel)
			s.absByRel[rel] = abs
		} else if err := s.recordOriginal(abs, rel); err != nil {
			return err
		}
	}
	delete(s.netDiffCache, abs)
	if s.dryRun || s.atomic {
		_, exists := s.staged[abs]
		if !exists {
			s.stagedOrder = append(s.stagedOrder, abs)
		}
		s.staged[abs] = data
		s.indexStagedPath(abs, data, !exists)
		return nil
	}
	if err := s.checkWriteAllowedData(abs, rel, data); err != nil {
		return err
	}
	if err := s.writeResolvedFile(abs, data); err != nil {
		return err
	}
	s.committedOnDisk[abs] = true
	s.indexCommittedPath(abs)
	if !s.committedDataDisabled {
		if s.committedData == nil {
			s.committedData = make(map[string][]byte)
		}
		s.committedData[abs] = data
	}
	return nil
}

func (s *sandbox) commitStaged() error {
	if s.dryRun || len(s.stagedOrder) == 0 {
		return nil
	}
	// Clear cached parent directories before re-verifying staged paths so any
	// external directory-to-symlink swap between stage and commit is caught.
	s.dirCache.Clear()
	type stagedCommit struct {
		origAbs     string
		resolvedAbs string
		resolvedRel string
		data        []byte
	}
	entries := make([]stagedCommit, 0, len(s.stagedOrder))
	// Pre-flight validate all staged paths before writing anything to disk
	// so atomic commits cannot partially materialize a bare Git repository.
	for _, abs := range s.stagedOrder {
		resolvedAbs, resolvedRel, err := s.resolvePath(abs)
		if err != nil {
			return err
		}
		data := s.staged[abs]
		if err := s.checkWriteAllowedData(resolvedAbs, resolvedRel, data); err != nil {
			return err
		}
		entries = append(entries, stagedCommit{
			origAbs:     abs,
			resolvedAbs: resolvedAbs,
			resolvedRel: resolvedRel,
			data:        data,
		})
	}
	if !s.committedDataDisabled && s.committedData == nil {
		s.committedData = make(map[string][]byte, len(entries))
	}
	for _, entry := range entries {
		if err := s.checkWriteAllowedData(entry.resolvedAbs, entry.resolvedRel, entry.data); err != nil {
			return err
		}
		if err := s.writeResolvedFile(entry.resolvedAbs, entry.data); err != nil {
			return err
		}
		s.committedOnDisk[entry.origAbs] = true
		s.indexCommittedPath(entry.origAbs)
		if !s.committedDataDisabled {
			s.committedData[entry.origAbs] = entry.data
		}
	}
	s.staged = make(map[string][]byte)
	s.stagedOrder = nil
	s.stagedCommonDirs = nil
	return nil
}

func (s *sandbox) revertAll() (int, error) {
	reverted := len(s.originalOrder)
	var firstErr error
	if !s.dryRun {
		// Clear cached parent directories before re-verifying reverted paths so
		// any directory-to-symlink swap prior to revert is caught.
		s.dirCache.Clear()
		for _, rel := range s.originalOrder {
			abs := s.absByRel[rel]
			if !s.committedOnDisk[abs] {
				continue
			}
			orig := s.originals[abs]
			if orig.existed {
				if err := s.writeContainedFile(abs, orig.data); err != nil && firstErr == nil {
					firstErr = err
				}
			} else {
				resolvedAbs, resolvedRel, rerr := s.resolvePath(abs)
				if rerr != nil {
					if firstErr == nil {
						firstErr = rerr
					}
					continue
				}
				if cerr := s.checkWriteAllowed(resolvedAbs, resolvedRel); cerr != nil {
					if firstErr == nil {
						firstErr = cerr
					}
					continue
				}
				if err := s.removeResolvedFile(resolvedAbs); err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
					firstErr = err
				} else {
					s.invalidateDirCachePath(resolvedAbs)
					s.invalidateCommonDirCacheForPath(resolvedAbs)
				}
			}
		}
	}
	s.staged = make(map[string][]byte)
	s.stagedOrder = nil
	s.stagedOrCommittedLayout = nil
	s.stagedCommonDirs = nil
	s.committedCommonDirs = nil
	s.commonDirDiskCache = nil
	s.workspaceCommonDirs = nil
	s.invalidateGlobalWorkspaceCommonDirCache()
	s.originals = make(map[string]origFileSnap)
	s.originalOrder = nil
	s.absByRel = make(map[string]string)
	s.committedOnDisk = make(map[string]bool)
	s.invalidateCommittedData()
	s.netDiffCache = make(map[string]cachedNetDiff)
	s.diffBytes = 0
	return reverted, firstErr
}

const (
	maxSyntaxCheckWarnings   = 10
	maxSyntaxCheckFiles      = 20
	maxSyntaxCheckFileBytes  = 1024 * 1024     // 1 MiB per file
	maxSyntaxCheckTotalBytes = 2 * 1024 * 1024 // 2 MiB per turn
)

func isSyntaxCheckEligible(rel string, data []byte) bool {
	if len(data) == 0 || len(data) > maxSyntaxCheckFileBytes {
		return false
	}
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".go", ".json":
		return true
	default:
		return false
	}
}

func checkEditedFileSyntax(rel string, data []byte) string {
	if len(data) == 0 || len(data) > maxSyntaxCheckFileBytes {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(rel))
	switch ext {
	case ".go":
		fset := token.NewFileSet()
		_, err := parser.ParseFile(fset, rel, data, parser.SkipObjectResolution)
		if err == nil {
			return ""
		}
		msg := strings.TrimSpace(err.Error())
		if nl := strings.IndexByte(msg, '\n'); nl >= 0 {
			msg = msg[:nl]
		}
		if len(msg) > 180 {
			msg = trimUTF8Prefix(msg, 177) + "..."
		}
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "string literal not terminated") || strings.Contains(lower, "newline in string") || strings.Contains(lower, "illegal character") {
			msg += " (hint: in JS template literals, escape \\n as \\\\n or use String.raw)"
		}
		return msg
	case ".json":
		if json.Valid(data) {
			return ""
		}
		var sink any
		if err := json.Unmarshal(data, &sink); err != nil {
			msg := strings.TrimSpace(err.Error())
			if len(msg) > 160 {
				msg = trimUTF8Prefix(msg, 157) + "..."
			}
			return fmt.Sprintf("%s: invalid JSON: %s", rel, msg)
		}
		return fmt.Sprintf("%s: invalid JSON", rel)
	default:
		return ""
	}
}

type syntaxCandidate struct {
	rel  string
	data []byte
}

func checkEditedFilesSyntaxParallel(candidates []syntaxCandidate) []string {
	if len(candidates) == 0 {
		return nil
	}
	workers := min(runtime.GOMAXPROCS(0), len(candidates), 8)
	if len(candidates) == 1 || workers <= 1 {
		var warnings []string
		for _, c := range candidates {
			if warn := checkEditedFileSyntax(c.rel, c.data); warn != "" {
				warnings = append(warnings, warn)
				if len(warnings) >= maxSyntaxCheckWarnings {
					break
				}
			}
		}
		return warnings
	}

	results := make([]string, len(candidates))
	var nextIdx atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(candidates) {
					return
				}
				c := candidates[idx]
				results[idx] = checkEditedFileSyntax(c.rel, c.data)
			}
		}()
	}
	wg.Wait()

	var warnings []string
	for _, warn := range results {
		if warn == "" {
			continue
		}
		warnings = append(warnings, warn)
		if len(warnings) >= maxSyntaxCheckWarnings {
			break
		}
	}
	return warnings
}

// computeNetDiffs produces one clean net diff per modified file (original disk content vs final content).
func (s *sandbox) computeNetDiffs(committedOnly bool) (edited []string, diffs []string) {
	s.diffBytes = 0
	s.syntaxWarnings = nil
	omittedFiles := 0
	syntaxBytesChecked := 0
	syntaxBudgetExhausted := false
	var syntaxCandidates []syntaxCandidate
	for _, rel := range s.originalOrder {
		abs := s.absByRel[rel]
		if committedOnly && !s.committedOnDisk[abs] {
			continue
		}
		orig := s.originals[abs]
		var curBytes []byte
		var readErr error
		if !committedOnly {
			if stData, ok := s.staged[abs]; ok {
				curBytes = stData
			} else if cmData, ok := s.committedData[abs]; ok {
				curBytes = cmData
			} else {
				curBytes, readErr = s.readDiskFileBounded(abs)
			}
		} else if cmData, ok := s.committedData[abs]; ok {
			curBytes = cmData
		} else {
			curBytes, readErr = s.readDiskFileBounded(abs)
		}
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			edited = append(edited, rel)
			if s.diffMode != "none" {
				if len(diffs) < 20 {
					diffs = append(diffs, fmt.Sprintf("--- %s (diff skipped: %v)", rel, readErr))
				} else {
					omittedFiles++
				}
			}
			continue
		}
		if orig.existed && bytes.Equal(orig.data, curBytes) {
			continue
		}
		edited = append(edited, rel)
		if s.diffMode != "none" && !syntaxBudgetExhausted &&
			len(syntaxCandidates) < maxSyntaxCheckFiles &&
			isSyntaxCheckEligible(rel, curBytes) {
			if syntaxBytesChecked+len(curBytes) > maxSyntaxCheckTotalBytes {
				syntaxBudgetExhausted = true
			} else {
				syntaxBytesChecked += len(curBytes)
				syntaxCandidates = append(syntaxCandidates, syntaxCandidate{
					rel:  rel,
					data: curBytes,
				})
			}
		}
		if s.diffMode != "none" {
			if len(diffs) < 20 {
				if d := s.formatNetDiff(abs, rel, orig.data, curBytes); d != "" {
					diffs = append(diffs, d)
				}
			} else {
				omittedFiles++
			}
		}
	}
	if len(syntaxCandidates) > 0 {
		s.syntaxWarnings = checkEditedFilesSyntaxParallel(syntaxCandidates)
	}
	if omittedFiles > 0 {
		diffs = append(diffs, fmt.Sprintf("... (+%d more edited files omitted from diffs)", omittedFiles))
	}
	return edited, diffs
}

func normalizeDiffMode(raw string, dryRun bool) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "none", "stat", "compact", "full", "auto":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		if dryRun {
			return "compact"
		}
		return "auto"
	}
}

func (s *sandbox) formatDiff(rel, oldText, newText string) string {
	return s.formatDiffWithCache("", rel, oldText, newText, nil, false)
}

func (s *sandbox) putNetDiffCache(abs string, entry cachedNetDiff) {
	if s.netDiffCache == nil {
		s.netDiffCache = make(map[string]cachedNetDiff)
	}
	s.netDiffCache[abs] = entry
}

// formatDiffForEdit formats a diff for fs.edit / fs.editLines and caches the result
// for computeNetDiffs when the pre-edit bytes match the recorded original file.
func (s *sandbox) formatDiffForEdit(abs, rel string, oldBytes []byte, oldText string, newBytes []byte, newText string) string {
	orig, hasOrig := s.originals[abs]
	canCache := hasOrig && bytes.Equal(oldBytes, orig.data)
	return s.formatDiffWithCache(abs, rel, oldText, newText, newBytes, canCache)
}

func (s *sandbox) formatDiffForEditBytes(abs, rel string, oldBytes, newBytes []byte) string {
	orig, hasOrig := s.originals[abs]
	canCache := hasOrig && bytes.Equal(oldBytes, orig.data)
	return s.formatDiffBytesWithCache(abs, rel, oldBytes, newBytes, canCache)
}

func (s *sandbox) formatDiffBytesWithCache(abs, rel string, oldBytes, newBytes []byte, canCache bool) string {
	if s.diffMode == "none" || bytes.Equal(oldBytes, newBytes) {
		return ""
	}
	ctxLines := 3
	if s.diffMode == "stat" || (s.diffMode != "compact" && s.diffMode != "full" && s.diffBytes >= 2600) {
		ctxLines = 0
	}
	origWin, curWin, baseLine := trimCommonLineWindowBytes(oldBytes, newBytes, ctxLines)
	oldText := string(origWin)
	newText := string(curWin)

	switch s.diffMode {
	case "stat":
		added, removed := diffStats(oldText, newText)
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:       rel,
				postBytes: newBytes,
				added:     added,
				removed:   removed,
				hasCounts: true,
			})
		}
		return formatDiffStat(rel, added, removed)
	case "compact":
		ops := myersLineDiff(strings.Split(oldText, "\n"), strings.Split(newText, "\n"))
		d := formatSimpleDiffFromOpsWithOffset(rel, ops, 20, baseLine)
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:         rel,
				postBytes:   newBytes,
				compactDiff: d,
				hasCompact:  true,
			})
		}
		return d
	case "full":
		ops := myersLineDiff(strings.Split(oldText, "\n"), strings.Split(newText, "\n"))
		d := formatSimpleDiffFromOpsWithOffset(rel, ops, 60, baseLine)
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:       rel,
				postBytes: newBytes,
				fullDiff:  d,
				hasFull:   true,
			})
		}
		return d
	default: // "auto": compact ±3-line diff for small edits while within inline budget, else stat
		maxTraceD := 25
		if s.diffBytes >= 2600 {
			maxTraceD = 0
		}
		res := myersLineDiffWithLimit(strings.Split(oldText, "\n"), strings.Split(newText, "\n"), maxTraceD)
		if res.added+res.removed <= 25 && s.diffBytes < 2600 && res.hasOps {
			d := formatSimpleDiffFromOpsWithOffset(rel, res.ops, 20, baseLine)
			if canCache {
				s.putNetDiffCache(abs, cachedNetDiff{
					rel:         rel,
					postBytes:   newBytes,
					added:       res.added,
					removed:     res.removed,
					hasCounts:   true,
					compactDiff: d,
					hasCompact:  true,
				})
			}
			if s.diffBytes+len(d) <= 3200 {
				s.diffBytes += len(d)
				return d
			}
			st := formatDiffStat(rel, res.added, res.removed)
			s.diffBytes += len(st)
			return st
		}
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:       rel,
				postBytes: newBytes,
				added:     res.added,
				removed:   res.removed,
				hasCounts: true,
			})
		}
		st := formatDiffStat(rel, res.added, res.removed)
		s.diffBytes += len(st)
		return st
	}
}

func (s *sandbox) formatDiffWithCache(abs, rel, oldText, newText string, newBytes []byte, canCache bool) string {
	switch s.diffMode {
	case "none":
		return ""
	case "stat":
		added, removed := diffStats(oldText, newText)
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:       rel,
				postBytes: newBytes,
				added:     added,
				removed:   removed,
				hasCounts: true,
			})
		}
		return formatDiffStat(rel, added, removed)
	case "compact":
		d := makeSimpleDiff(rel, oldText, newText, 20)
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:         rel,
				postBytes:   newBytes,
				compactDiff: d,
				hasCompact:  true,
			})
		}
		return d
	case "full":
		d := makeSimpleDiff(rel, oldText, newText, 60)
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:       rel,
				postBytes: newBytes,
				fullDiff:  d,
				hasFull:   true,
			})
		}
		return d
	default: // "auto": compact ±3-line diff for small edits while within inline budget, else stat
		if oldText == newText {
			return ""
		}
		maxTraceD := myersEarlyAbortProbeD
		if s.diffBytes >= 2600 {
			maxTraceD = 0
		}
		res := myersLineDiffWithLimit(strings.Split(oldText, "\n"), strings.Split(newText, "\n"), maxTraceD)
		if res.added+res.removed <= myersEarlyAbortProbeD && s.diffBytes < 2600 && res.hasOps {
			d := formatSimpleDiffFromOps(rel, res.ops, 20)
			if canCache {
				s.putNetDiffCache(abs, cachedNetDiff{
					rel:         rel,
					postBytes:   newBytes,
					added:       res.added,
					removed:     res.removed,
					hasCounts:   true,
					compactDiff: d,
					hasCompact:  true,
				})
			}
			if s.diffBytes+len(d) <= 3200 {
				s.diffBytes += len(d)
				return d
			}
			st := formatDiffStat(rel, res.added, res.removed)
			s.diffBytes += len(st)
			return st
		}
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:       rel,
				postBytes: newBytes,
				added:     res.added,
				removed:   res.removed,
				hasCounts: true,
			})
		}
		st := formatDiffStat(rel, res.added, res.removed)
		s.diffBytes += len(st)
		return st
	}
}

// formatNetDiff returns the net diff for computeNetDiffs, reusing netDiffCache when
// post-edit content matches and the cached representation satisfies current budget rules.
func (s *sandbox) formatNetDiff(abs, rel string, origBytes, curBytes []byte) string {
	if s.diffMode == "none" {
		return ""
	}
	if entry, ok := s.netDiffCache[abs]; ok && entry.rel == rel && bytes.Equal(entry.postBytes, curBytes) {
		switch s.diffMode {
		case "stat":
			if entry.hasCounts {
				return formatDiffStat(rel, entry.added, entry.removed)
			}
		case "compact":
			if entry.hasCompact {
				return entry.compactDiff
			}
		case "full":
			if entry.hasFull {
				return entry.fullDiff
			}
		default: // "auto"
			if entry.hasCounts {
				if entry.added+entry.removed <= 25 && s.diffBytes < 2600 {
					if entry.hasCompact {
						d := entry.compactDiff
						if s.diffBytes+len(d) <= 3200 {
							s.diffBytes += len(d)
							return d
						}
						st := formatDiffStat(rel, entry.added, entry.removed)
						s.diffBytes += len(st)
						return st
					}
					// Cached entry only has counts (e.g. fs.edit ran with diffBytes >= 2600),
					// while computeNetDiffs has budget for a compact diff; recompute below.
				} else {
					st := formatDiffStat(rel, entry.added, entry.removed)
					s.diffBytes += len(st)
					return st
				}
			}
		}
	}
	return s.formatDiffBytesWithCache("", rel, origBytes, curBytes, false)
}

// validateFilesMapPath rejects mis-serialized or malformed keys in the top-level
// code_exec `files` map (e.g. literal double quotes emitted by tool-call serializers
// around keys containing '/', control characters, or empty/whitespace-only keys).
func validateFilesMapPath(relPath string) error {
	if strings.TrimSpace(relPath) == "" {
		return errors.New("empty path is not allowed")
	}
	for _, r := range relPath {
		if r == '"' {
			return errors.New(`path contains literal double quote '"' (likely a mis-serialized map key; pass raw contents via simple vars keys like vars.a + fs.write("path/to/file", vars.a) instead)`)
		}
		if unicode.IsControl(r) {
			return fmt.Errorf("path contains control character %U", r)
		}
	}
	return nil
}

func (s *sandbox) resolvePath(rel string) (string, string, error) {
	if s.resolveHook != nil {
		s.resolveHook()
	}
	if rel == "" {
		rel = "."
	}
	var target string
	if filepath.IsAbs(rel) {
		target = filepath.Clean(rel)
	} else {
		target = filepath.Clean(filepath.Join(s.root, rel))
	}
	// Resolve symlinks on root (using cached realRoot when already canonicalized) and fail closed.
	realRoot := s.realRoot
	if realRoot == "" {
		var err error
		realRoot, err = filepath.EvalSymlinks(s.root)
		if err != nil {
			return "", "", fmt.Errorf("failed to resolve workspace root %q: %w", s.root, err)
		}
	}
	checkPath, err := safepath.ResolveCanonicalPathWithCache(realRoot, target, &s.dirCache)
	if err != nil {
		return "", "", fmt.Errorf("failed to resolve path %q: %w", rel, err)
	}

	relOut, ok := safepath.RelWithinRoot(realRoot, checkPath)
	if !ok {
		return "", "", fmt.Errorf("path %q escapes workspace root %q", rel, s.root)
	}
	return checkPath, filepath.ToSlash(relOut), nil
}

func isIdentRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '$'
}

func findLiteralMatchesBytes(data, target []byte, wholeWord bool) [][2]int {
	if len(target) == 0 {
		return nil
	}
	var spans [][2]int
	pos := 0
	for pos <= len(data)-len(target) {
		idx := bytes.Index(data[pos:], target)
		if idx < 0 {
			break
		}
		start := pos + idx
		end := start + len(target)
		if wholeWord {
			if start > 0 {
				prevR, _ := utf8.DecodeLastRune(data[:start])
				if isIdentRune(prevR) {
					pos = start + 1
					continue
				}
			}
			if end < len(data) {
				nextR, _ := utf8.DecodeRune(data[end:])
				if isIdentRune(nextR) {
					pos = start + 1
					continue
				}
			}
		}
		spans = append(spans, [2]int{start, end})
		pos = end
	}
	return spans
}

func applySpanReplacementsBytes(data []byte, spans [][2]int, replacement []byte) []byte {
	outLen := len(data)
	for _, sp := range spans {
		outLen += len(replacement) - (sp[1] - sp[0])
	}
	out := make([]byte, 0, outLen)
	last := 0
	for _, sp := range spans {
		out = append(out, data[last:sp[0]]...)
		out = append(out, replacement...)
		last = sp[1]
	}
	out = append(out, data[last:]...)
	return out
}

// lazyEditResult backs the JS object returned by fs.edit and fs.editLines so that
// scripts ignoring res.diff pay zero diff-formatting cost while reading res.diff
// computes and memoizes the exact diff on demand.
type lazyEditResult struct {
	vm           *goja.Runtime
	sb           *sandbox
	abs          string
	rel          string
	oldBytes     []byte
	newBytes     []byte
	occurrences  int
	editsApplied int
	startLine    int
	endLine      int
	isMulti      bool
	isLines      bool
	dryRun       bool
	hasDiff      bool
	diffComputed bool
	cachedDiff   string
	extra        map[string]goja.Value
	deleted      map[string]bool
}

func (r *lazyEditResult) diffString() string {
	if !r.diffComputed {
		r.cachedDiff = r.sb.formatDiffForEditBytes(r.abs, r.rel, r.oldBytes, r.newBytes)
		r.diffComputed = true
	}
	return r.cachedDiff
}

func (r *lazyEditResult) toMap() map[string]any {
	out := make(map[string]any, 8+len(r.extra))
	if r.deleted == nil || !r.deleted["ok"] {
		out["ok"] = true
	}
	if r.deleted == nil || !r.deleted["changed"] {
		out["changed"] = true
	}
	if r.deleted == nil || !r.deleted["file"] {
		out["file"] = r.rel
	}
	if r.deleted == nil || !r.deleted["dryRun"] {
		out["dryRun"] = r.dryRun
	}
	if r.isLines {
		if r.deleted == nil || !r.deleted["startLine"] {
			out["startLine"] = int64(r.startLine)
		}
		if r.deleted == nil || !r.deleted["endLine"] {
			out["endLine"] = int64(r.endLine)
		}
	} else {
		if r.deleted == nil || !r.deleted["occurrences"] {
			out["occurrences"] = int64(r.occurrences)
		}
		if r.isMulti && (r.deleted == nil || !r.deleted["editsApplied"]) {
			out["editsApplied"] = int64(r.editsApplied)
		}
	}
	if r.hasDiff && (r.deleted == nil || !r.deleted["diff"]) {
		if d := r.diffString(); d != "" {
			out["diff"] = d
		}
	}
	for k, v := range r.extra {
		if v == nil || goja.IsUndefined(v) {
			out[k] = nil
		} else {
			out[k] = normalizeExportedResult(v.Export(), 0)
		}
	}
	return out
}

func normalizeExportedResult(v any, depth int) any {
	if depth > 16 || v == nil {
		return v
	}
	switch x := v.(type) {
	case *lazyEditResult:
		return x.toMap()
	case map[string]any:
		for k, val := range x {
			if norm := normalizeExportedResult(val, depth+1); norm != nil {
				x[k] = norm
			}
		}
		return x
	case []any:
		for i, val := range x {
			if norm := normalizeExportedResult(val, depth+1); norm != nil {
				x[i] = norm
			}
		}
		return x
	default:
		return v
	}
}

func (r *lazyEditResult) hasStandardKey(key string) bool {
	switch key {
	case "ok", "changed", "file", "dryRun":
		return true
	case "occurrences":
		return !r.isLines
	case "editsApplied":
		return !r.isLines && r.isMulti
	case "startLine", "endLine":
		return r.isLines
	case "diff":
		return r.hasDiff
	default:
		return false
	}
}

func (r *lazyEditResult) Get(key string) goja.Value {
	if r.deleted != nil && r.deleted[key] {
		return nil
	}
	if r.extra != nil {
		if v, ok := r.extra[key]; ok {
			return v
		}
	}
	switch key {
	case "ok", "changed":
		return r.vm.ToValue(true)
	case "file":
		return r.vm.ToValue(r.rel)
	case "dryRun":
		return r.vm.ToValue(r.dryRun)
	case "occurrences":
		if !r.isLines {
			return r.vm.ToValue(r.occurrences)
		}
	case "editsApplied":
		if !r.isLines && r.isMulti {
			return r.vm.ToValue(r.editsApplied)
		}
	case "startLine":
		if r.isLines {
			return r.vm.ToValue(r.startLine)
		}
	case "endLine":
		if r.isLines {
			return r.vm.ToValue(r.endLine)
		}
	case "diff":
		if !r.hasDiff {
			return nil
		}
		if d := r.diffString(); d != "" {
			return r.vm.ToValue(d)
		}
		return goja.Undefined()
	}
	return nil
}

func (r *lazyEditResult) Set(key string, val goja.Value) bool {
	if r.deleted != nil {
		delete(r.deleted, key)
	}
	if r.extra == nil {
		r.extra = make(map[string]goja.Value)
	}
	r.extra[key] = val
	return true
}

func (r *lazyEditResult) Has(key string) bool {
	if r.deleted != nil && r.deleted[key] {
		return false
	}
	if r.hasStandardKey(key) {
		return true
	}
	if r.extra != nil {
		_, ok := r.extra[key]
		return ok
	}
	return false
}

func (r *lazyEditResult) Delete(key string) bool {
	if r.extra != nil {
		delete(r.extra, key)
	}
	if r.deleted == nil {
		r.deleted = make(map[string]bool)
	}
	r.deleted[key] = true
	return true
}

func (r *lazyEditResult) Keys() []string {
	keys := make([]string, 0, 8+len(r.extra))
	addIfPresent := func(k string) {
		if r.deleted == nil || !r.deleted[k] {
			keys = append(keys, k)
		}
	}
	addIfPresent("ok")
	addIfPresent("changed")
	if r.isLines {
		addIfPresent("file")
		addIfPresent("startLine")
		addIfPresent("endLine")
		addIfPresent("dryRun")
	} else {
		addIfPresent("occurrences")
		addIfPresent("file")
		addIfPresent("dryRun")
		if r.isMulti {
			addIfPresent("editsApplied")
		}
	}
	if r.hasDiff {
		addIfPresent("diff")
	}
	for k := range r.extra {
		if !r.hasStandardKey(k) {
			keys = append(keys, k)
		}
	}
	return keys
}
