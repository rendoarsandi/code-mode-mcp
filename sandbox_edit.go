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
	"strings"
	"unicode"
	"unicode/utf8"

	"code-mode-mcp/internal/safepath"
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

func (s *sandbox) writeResolvedFile(resolvedAbs string, data []byte) error {
	err := os.WriteFile(resolvedAbs, data, 0644)
	if err == nil {
		s.invalidateCommonDirCacheForPath(resolvedAbs)
		s.invalidateZipCachePath(resolvedAbs)
		s.gitValidationCache = nil
		s.invalidateGlobalGitValidationCache(filepath.Dir(resolvedAbs))
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parentDir := filepath.Dir(resolvedAbs)
	if err := os.MkdirAll(parentDir, 0755); err != nil {
		return err
	}
	s.invalidateDirCachePath(parentDir)
	var resolvedRel string
	resolvedAbs, resolvedRel, err = s.resolvePath(resolvedAbs)
	if err != nil {
		return err
	}
	if err := s.checkWriteAllowedData(resolvedAbs, resolvedRel, data); err != nil {
		return err
	}
	if err := os.WriteFile(resolvedAbs, data, 0644); err != nil {
		return err
	}
	s.invalidateCommonDirCacheForPath(resolvedAbs)
	s.invalidateZipCachePath(resolvedAbs)
	s.gitValidationCache = nil
	s.invalidateGlobalGitValidationCache(filepath.Dir(resolvedAbs))
	return nil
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
		if err := s.checkWriteAllowed(resolvedAbs, resolvedRel); err != nil {
			return err
		}
		entries = append(entries, stagedCommit{
			origAbs:     abs,
			resolvedAbs: resolvedAbs,
			data:        s.staged[abs],
		})
	}
	if !s.committedDataDisabled && s.committedData == nil {
		s.committedData = make(map[string][]byte, len(entries))
	}
	for _, entry := range entries {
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
				if err := os.Remove(resolvedAbs); err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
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

// computeNetDiffs produces one clean net diff per modified file (original disk content vs final content).
func (s *sandbox) computeNetDiffs(committedOnly bool) (edited []string, diffs []string) {
	s.diffBytes = 0
	s.syntaxWarnings = nil
	omittedFiles := 0
	syntaxFilesChecked := 0
	syntaxBytesChecked := 0
	syntaxBudgetExhausted := false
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
			len(s.syntaxWarnings) < maxSyntaxCheckWarnings &&
			syntaxFilesChecked < maxSyntaxCheckFiles &&
			isSyntaxCheckEligible(rel, curBytes) {
			if syntaxBytesChecked+len(curBytes) > maxSyntaxCheckTotalBytes {
				syntaxBudgetExhausted = true
			} else {
				syntaxFilesChecked++
				syntaxBytesChecked += len(curBytes)
				if warn := checkEditedFileSyntax(rel, curBytes); warn != "" {
					s.syntaxWarnings = append(s.syntaxWarnings, warn)
				}
			}
		}
		if len(diffs) < 20 {
			if d := s.formatNetDiff(abs, rel, orig.data, curBytes); d != "" {
				diffs = append(diffs, d)
			}
		} else {
			omittedFiles++
		}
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
		maxTraceD := 25
		if s.diffBytes >= 2600 {
			maxTraceD = 0
		}
		res := myersLineDiffWithLimit(strings.Split(oldText, "\n"), strings.Split(newText, "\n"), maxTraceD)
		if res.added+res.removed <= 25 && s.diffBytes < 2600 && res.hasOps {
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
	return s.formatDiff(rel, string(origBytes), string(curBytes))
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

func findLiteralMatches(text, target string, wholeWord bool) [][2]int {
	if target == "" {
		return nil
	}
	var spans [][2]int
	pos := 0
	for pos <= len(text)-len(target) {
		idx := strings.Index(text[pos:], target)
		if idx < 0 {
			break
		}
		start := pos + idx
		end := start + len(target)
		if wholeWord {
			if start > 0 {
				prevR, _ := utf8.DecodeLastRuneInString(text[:start])
				if isIdentRune(prevR) {
					pos = start + 1
					continue
				}
			}
			if end < len(text) {
				nextR, _ := utf8.DecodeRuneInString(text[end:])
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

func applySpanReplacements(text string, spans [][2]int, replacement string) string {
	var b strings.Builder
	last := 0
	for _, sp := range spans {
		b.WriteString(text[last:sp[0]])
		b.WriteString(replacement)
		last = sp[1]
	}
	b.WriteString(text[last:])
	return b.String()
}
