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
					rel:         rel,
					orig:        orig.data,
					origExisted: orig.existed,
					data:        curBytes,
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
	if s.diffMode == "none" || bytes.Equal(oldBytes, newBytes) {
		return ""
	}
	ctxLines := 3
	if s.diffMode == "stat" || (s.diffMode != "compact" && s.diffMode != "full" && s.diffBytes >= 2600) {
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
		ops := myersLineDiff(oldLines, newLines)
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
		ops := myersLineDiff(oldLines, newLines)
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
		res := myersLineDiffWithLimit(oldLines, newLines, maxTraceD)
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
