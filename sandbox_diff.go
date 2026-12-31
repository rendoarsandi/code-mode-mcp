package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
	"unsafe"
)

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

type editedFileChange struct {
	abs       string
	rel       string
	origBytes []byte
	curBytes  []byte
	readErr   error
}

// scanEditedFiles identifies modified files and runs syntax checks without formatting diffs yet.
func (s *sandbox) scanEditedFiles(committedOnly bool) (edited []string, changes []editedFileChange) {
	s.syntaxWarnings = nil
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
			changes = append(changes, editedFileChange{abs: abs, rel: rel, readErr: readErr})
			continue
		}
		if orig.existed && bytes.Equal(orig.data, curBytes) {
			continue
		}
		edited = append(edited, rel)
		changes = append(changes, editedFileChange{abs: abs, rel: rel, origBytes: orig.data, curBytes: curBytes})
		if s.diffMode != "none" && !syntaxBudgetExhausted &&
			len(syntaxCandidates) < maxSyntaxCheckFiles &&
			isSyntaxCheckEligible(rel, curBytes) {
			if syntaxBytesChecked+len(curBytes) > maxSyntaxCheckTotalBytes {
				syntaxBudgetExhausted = true
			} else {
				syntaxBytesChecked += len(curBytes)
				syntaxCandidates = append(syntaxCandidates, syntaxCandidate{
					rel:         rel,
					orig:        orig.data,
					origExisted: orig.existed,
					data:        curBytes,
				})
			}
		}
	}
	if len(syntaxCandidates) > 0 {
		s.syntaxWarnings = checkEditedFilesSyntaxParallel(syntaxCandidates)
	}
	return edited, changes
}

// formatScannedDiffs formats scanned file changes within maxDiffBytes (0 = legacy unbudgeted mode),
// degrading gracefully from unified hunks to stat lines to omitted-file counts.
func (s *sandbox) formatScannedDiffs(changes []editedFileChange, maxDiffBytes int) (diffs []string) {
	s.diffBytes = 0
	if s.diffMode == "none" || len(changes) == 0 {
		return nil
	}
	budgeted := maxDiffBytes > 0
	avail := maxDiffBytes - len("--- diffs ---\n")
	if budgeted && avail <= 0 {
		return nil
	}
	const maxDiffFiles = 20
	omittedFiles := 0
	for i, ch := range changes {
		if len(diffs) >= maxDiffFiles {
			omittedFiles++
			continue
		}
		remAfter := len(changes) - i - 1
		omittedReserve := 0
		if budgeted && remAfter > 0 {
			omittedReserve = len("... (+ more edited files omitted from diffs)\n") + decimalLen(remAfter+1)
		}
		if ch.readErr != nil && !errors.Is(ch.readErr, os.ErrNotExist) {
			entry := fmt.Sprintf("--- %s (diff skipped: %v)", ch.rel, ch.readErr)
			if budgeted {
				entryLen := len(entry) + 1
				if s.diffBytes+entryLen+omittedReserve <= avail {
					diffs = append(diffs, entry)
					s.diffBytes += entryLen
				} else {
					omittedFiles++
				}
			} else {
				diffs = append(diffs, entry)
			}
			continue
		}
		if !budgeted {
			if d := s.formatNetDiff(ch.abs, ch.rel, ch.origBytes, ch.curBytes); d != "" {
				diffs = append(diffs, d)
			}
			continue
		}
		entryBudget := avail - s.diffBytes - omittedReserve
		if entryBudget < len(ch.rel)+len(" (+0/-0 lines)\n") {
			omittedFiles++
			continue
		}
		remShownCap := min(remAfter, maxDiffFiles-len(diffs)-1)
		statFloor := min(remShownCap*48, avail/2)
		unifiedBudget := max(entryBudget-statFloor, 0)
		d := s.formatNetDiffWithBudget(ch.abs, ch.rel, ch.origBytes, ch.curBytes, unifiedBudget)
		if d == "" {
			continue
		}
		entryLen := len(strings.TrimRight(d, "\n")) + 1
		if entryLen <= entryBudget {
			diffs = append(diffs, d)
			s.diffBytes += entryLen
		} else {
			omittedFiles++
		}
	}
	if omittedFiles > 0 {
		omittedLine := fmt.Sprintf("... (+%d more edited files omitted from diffs)", omittedFiles)
		if !budgeted || s.diffBytes+len(omittedLine)+1 <= avail {
			diffs = append(diffs, omittedLine)
			s.diffBytes += len(omittedLine) + 1
		}
	}
	return diffs
}

// computeNetDiffs produces one clean net diff per modified file (original disk content vs final content).
func (s *sandbox) computeNetDiffs(committedOnly bool) (edited []string, diffs []string) {
	return s.computeNetDiffsWithBudget(committedOnly, 0)
}

func (s *sandbox) computeNetDiffsWithBudget(committedOnly bool, maxDiffBytes int) (edited []string, diffs []string) {
	edited, changes := s.scanEditedFiles(committedOnly)
	return edited, s.formatScannedDiffs(changes, maxDiffBytes)
}

func validateDiffMode(raw string) error {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" {
		return nil
	}
	switch mode {
	case "none", "stat", "compact", "full", "auto":
		return nil
	default:
		return fmt.Errorf("invalid diffMode %q (valid: auto, stat, compact, full, none)", raw)
	}
}

func normalizeDiffMode(raw string, dryRun bool) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "none", "stat", "compact", "full", "auto":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		if dryRun {
			return "compact"
		}
		return "stat"
	}
}

func (s *sandbox) putNetDiffCache(abs string, entry cachedNetDiff) {
	if s.netDiffCache == nil {
		s.netDiffCache = make(map[string]cachedNetDiff)
	}
	s.netDiffCache[abs] = entry
}

func (s *sandbox) formatDiffForEditBytes(abs, rel string, oldBytes, newBytes []byte) string {
	orig, hasOrig := s.originals[abs]
	canCache := hasOrig && bytes.Equal(oldBytes, orig.data)
	return s.formatDiffBytesWithCache(abs, rel, oldBytes, newBytes, canCache)
}

// bytesToReadOnlyString returns a zero-copy read-only string view over b.
// Callers must ensure the returned string and any substrings derived from it
// never outlive or escape the immutable lifetime of b.
func bytesToReadOnlyString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

func (s *sandbox) formatDiffBytesWithCache(abs, rel string, oldBytes, newBytes []byte, canCache bool) string {
	return s.formatDiffBytesWithBudget(abs, rel, oldBytes, newBytes, canCache, -1)
}

// formatDiffBytesWithBudget formats a single file diff.
// unifiedBudget < 0 uses legacy unbudgeted mode (preserving exact diff_test.go parity/allocs).
// unifiedBudget >= 0 caps unified hunks (including trailing '\n') to unifiedBudget, degrading to stat.
func (s *sandbox) formatDiffBytesWithBudget(abs, rel string, oldBytes, newBytes []byte, canCache bool, unifiedBudget int) string {
	if s.diffMode == "none" || bytes.Equal(oldBytes, newBytes) {
		return ""
	}
	budgeted := unifiedBudget >= 0
	ctxLines := 3
	if s.diffMode == "stat" || (budgeted && unifiedBudget < 64) || (!budgeted && s.diffMode != "compact" && s.diffMode != "full" && s.diffBytes >= 2600) {
		ctxLines = 0
	}
	origWin, curWin, baseLine := trimCommonLineWindowBytes(oldBytes, newBytes, ctxLines)
	// Read-only views over origWin/curWin; neither view nor pooled line slices escape
	// because all returned/cached strings come from fmt.Sprintf or strings.Builder.String().
	oldText := bytesToReadOnlyString(origWin)
	newText := bytesToReadOnlyString(curWin)
	oldBuf, oldLines := splitLinesPooled(oldText)
	defer putDiffLinesBuf(oldBuf)
	newBuf, newLines := splitLinesPooled(newText)
	defer putDiffLinesBuf(newBuf)

	if budgeted && unifiedBudget < 64 && s.diffMode != "stat" {
		res := myersLineDiffWithLimit(oldLines, newLines, 0)
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:       rel,
				postBytes: newBytes,
				added:     res.added,
				removed:   res.removed,
				hasCounts: true,
			})
		}
		return formatDiffStat(rel, res.added, res.removed)
	}

	switch s.diffMode {
	case "stat":
		res := myersLineDiffWithLimit(oldLines, newLines, 0)
		added, removed := res.added, res.removed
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
		res := myersFormatUnifiedDiff(rel, oldLines, newLines, -1, 20, baseLine)
		d := res.diff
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
		if budgeted && len(strings.TrimRight(d, "\n"))+1 > unifiedBudget {
			return formatDiffStat(rel, res.added, res.removed)
		}
		return d
	case "full":
		res := myersFormatUnifiedDiff(rel, oldLines, newLines, -1, 60, baseLine)
		d := res.diff
		if canCache {
			s.putNetDiffCache(abs, cachedNetDiff{
				rel:       rel,
				postBytes: newBytes,
				added:     res.added,
				removed:   res.removed,
				hasCounts: true,
				fullDiff:  d,
				hasFull:   true,
			})
		}
		if budgeted && len(strings.TrimRight(d, "\n"))+1 > unifiedBudget {
			return formatDiffStat(rel, res.added, res.removed)
		}
		return d
	default: // "auto": compact ±3-line diff for small edits while within inline budget, else stat
		maxTraceD := 25
		if s.diffBytes >= 2600 {
			maxTraceD = 0
		}
		res := myersFormatUnifiedDiff(rel, oldLines, newLines, maxTraceD, 20, baseLine)
		if res.added+res.removed <= 25 && s.diffBytes < 2600 && res.hasDiff {
			d := res.diff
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
			if budgeted {
				dLen := len(strings.TrimRight(d, "\n")) + 1
				if dLen <= unifiedBudget && s.diffBytes+dLen <= 3200 {
					return d
				}
				return formatDiffStat(rel, res.added, res.removed)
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
		if !budgeted {
			s.diffBytes += len(st)
		}
		return st
	}
}

// formatNetDiff returns the net diff for computeNetDiffs, reusing netDiffCache when
// post-edit content matches and the cached representation satisfies current budget rules.
func (s *sandbox) formatNetDiff(abs, rel string, origBytes, curBytes []byte) string {
	return s.formatNetDiffWithBudget(abs, rel, origBytes, curBytes, -1)
}

func (s *sandbox) formatNetDiffWithBudget(abs, rel string, origBytes, curBytes []byte, unifiedBudget int) string {
	if s.diffMode == "none" {
		return ""
	}
	budgeted := unifiedBudget >= 0
	if entry, ok := s.netDiffCache[abs]; ok && entry.rel == rel && bytes.Equal(entry.postBytes, curBytes) {
		switch s.diffMode {
		case "stat":
			if entry.hasCounts {
				return formatDiffStat(rel, entry.added, entry.removed)
			}
		case "compact":
			if entry.hasCompact {
				if !budgeted || len(strings.TrimRight(entry.compactDiff, "\n"))+1 <= unifiedBudget {
					return entry.compactDiff
				}
				if entry.hasCounts {
					return formatDiffStat(rel, entry.added, entry.removed)
				}
			} else if budgeted && unifiedBudget < 64 && entry.hasCounts {
				return formatDiffStat(rel, entry.added, entry.removed)
			}
		case "full":
			if entry.hasFull {
				if !budgeted || len(strings.TrimRight(entry.fullDiff, "\n"))+1 <= unifiedBudget {
					return entry.fullDiff
				}
				if entry.hasCounts {
					return formatDiffStat(rel, entry.added, entry.removed)
				}
			} else if budgeted && unifiedBudget < 64 && entry.hasCounts {
				return formatDiffStat(rel, entry.added, entry.removed)
			}
		default: // "auto"
			if entry.hasCounts {
				if entry.added+entry.removed <= 25 && s.diffBytes < 2600 && (!budgeted || unifiedBudget >= 64) {
					if entry.hasCompact {
						d := entry.compactDiff
						if budgeted {
							dLen := len(strings.TrimRight(d, "\n")) + 1
							if dLen <= unifiedBudget && s.diffBytes+dLen <= 3200 {
								return d
							}
							return formatDiffStat(rel, entry.added, entry.removed)
						}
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
					if !budgeted {
						s.diffBytes += len(st)
					}
					return st
				}
			}
		}
	}
	return s.formatDiffBytesWithBudget("", rel, origBytes, curBytes, false, unifiedBudget)
}
