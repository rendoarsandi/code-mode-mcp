package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"
)

type walkedFile struct {
	rel      string
	abs      string
	verified bool
}

type walkEntryKind uint8

const (
	walkEntryRegular walkEntryKind = iota + 1
	walkEntryDir
	walkEntrySymlink
)

const (
	pathSepStr = string(filepath.Separator)
	isSlashSep = filepath.Separator == '/'
)

func joinAbsChild(dirAbs, name string) string {
	if len(dirAbs) > 0 && dirAbs[len(dirAbs)-1] == filepath.Separator {
		return dirAbs + name
	}
	return dirAbs + pathSepStr + name
}

func joinRelChild(dirRel, name string) string {
	if dirRel == "" {
		return strings.Clone(name)
	}
	return dirRel + "/" + name
}

func childRelFromAbs(childAbs string, absRelStart int, dirRel, name string) string {
	if isSlashSep && absRelStart <= len(childAbs) {
		return childAbs[absRelStart:]
	}
	return joinRelChild(dirRel, name)
}

type walkDirTask struct {
	abs string
	rel string
}

type walkDirQueue struct {
	mu      sync.Mutex
	cond    *sync.Cond
	pending []walkDirTask
	active  int
	done    bool
}

func newWalkDirQueue(initial []walkDirTask) *walkDirQueue {
	q := &walkDirQueue{pending: initial}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *walkDirQueue) pop() (walkDirTask, bool) {
	q.mu.Lock()
	for !q.done && len(q.pending) == 0 {
		if q.active == 0 {
			q.done = true
			q.cond.Broadcast()
			q.mu.Unlock()
			return walkDirTask{}, false
		}
		q.cond.Wait()
	}
	if q.done {
		q.mu.Unlock()
		return walkDirTask{}, false
	}
	idx := len(q.pending) - 1
	task := q.pending[idx]
	q.pending[idx] = walkDirTask{}
	q.pending = q.pending[:idx]
	q.active++
	q.mu.Unlock()
	return task, true
}

func (q *walkDirQueue) complete(dirs []walkDirTask, stopped bool) {
	q.mu.Lock()
	q.active--
	if stopped {
		q.done = true
		q.pending = q.pending[:0]
		q.cond.Broadcast()
	} else {
		if len(dirs) > 0 && !q.done {
			q.pending = append(q.pending, dirs...)
			if len(q.pending) == 1 {
				q.cond.Signal()
			} else {
				q.cond.Broadcast()
			}
		}
		if q.active == 0 && len(q.pending) == 0 {
			q.done = true
			q.cond.Broadcast()
		}
	}
	q.mu.Unlock()
}

func (s *sandbox) walkEntries(pattern string, maxFiles int, ignore []string) ([]walkedFile, bool, error) {
	return s.walkEntriesFiltered(pattern, maxFiles, ignore, nil)
}

func (s *sandbox) resolveWalkRealRoot() (string, bool, error) {
	realRoot := s.realRoot
	if realRoot == "" {
		var err error
		realRoot, err = filepath.EvalSymlinks(s.root)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", false, nil
			}
			return "", false, fmt.Errorf("failed to resolve workspace root %q: %w", s.root, err)
		}
	}
	return filepath.Clean(realRoot), true, nil
}

func (s *sandbox) verifyWalkedRegularFile(relSlash, absPath string, mode fs.FileMode) (string, bool) {
	if mode&fs.ModeSymlink != 0 {
		resolvedAbs, _, err := s.resolvePath(relSlash)
		if err != nil {
			return "", false
		}
		info, err := s.lstatPath(resolvedAbs)
		if err != nil || !info.Mode().IsRegular() {
			return "", false
		}
		return resolvedAbs, true
	}
	if !mode.IsRegular() {
		return "", false
	}
	return absPath, true
}

func (s *sandbox) walkLiteralEntry(realRoot, lit string, ignoreGlobs compiledGlobSet, allowView, allow func(rel string) bool) (walkedFile, bool) {
	if ignoreGlobs.MatchNormalized(lit) {
		return walkedFile{}, false
	}
	if allowView != nil && !allowView(lit) {
		return walkedFile{}, false
	}
	if allow != nil && !allow(lit) {
		return walkedFile{}, false
	}
	segs := strings.Split(lit, "/")
	cur := realRoot
	for _, seg := range segs[:len(segs)-1] {
		if defaultSkipDirs[seg] {
			return walkedFile{}, false
		}
		cur = filepath.Join(cur, seg)
		fi, err := s.lstatPath(cur)
		if err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			return walkedFile{}, false
		}
	}
	cur = filepath.Join(cur, segs[len(segs)-1])
	fi, err := s.lstatPath(cur)
	if err != nil {
		return walkedFile{}, false
	}
	abs, ok := s.verifyWalkedRegularFile(lit, cur, fi.Mode())
	if !ok {
		return walkedFile{}, false
	}
	return walkedFile{rel: lit, abs: abs, verified: true}, true
}

func (s *sandbox) narrowWalkRoot(realRoot, staticPrefix string, ignoreGlobs compiledGlobSet) (string, bool) {
	if staticPrefix == "" {
		return realRoot, true
	}
	hasDirPrune := ignoreGlobs.HasDirPruning()
	segs := strings.Split(staticPrefix, "/")
	cur := realRoot
	var relPrefix strings.Builder
	for i, seg := range segs {
		if defaultSkipDirs[seg] {
			return "", false
		}
		if i > 0 {
			relPrefix.WriteByte('/')
		}
		relPrefix.WriteString(seg)
		if hasDirPrune && ignoreGlobs.ShouldSkipDirNormalized(relPrefix.String()) {
			return "", false
		}
		cur = filepath.Join(cur, seg)
		fi, err := s.lstatPath(cur)
		if err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			return "", false
		}
	}
	return cur, true
}

type walkEntriesState[T any] struct {
	s           *sandbox
	ctx         context.Context
	includeGlob compiledGlob
	ignoreGlobs compiledGlobSet
	allowView   func(relView string) bool
	allow       func(rel string) bool
	makeItem    func(rel, abs string) T
	needAbs     bool
	hasDirPrune bool
	maxDepth    int
	absRelStart int
	maxFiles    int
	collected   atomic.Int64
	truncated   atomic.Bool
	stopped     atomic.Bool
}


func (w *walkEntriesState[T]) shouldStop() bool {
	if w.stopped.Load() {
		return true
	}
	if w.ctx != nil && w.ctx.Err() != nil {
		w.stopped.Store(true)
		return true
	}
	return false
}

func (w *walkEntriesState[T]) matchWalkRel(relView string) bool {
	return !w.ignoreGlobs.MatchNormalized(relView) && w.includeGlob.MatchNormalized(relView)
}

func (w *walkEntriesState[T]) handleWalkDir(dir walkDirTask, nameBytes []byte, nameView string, buf []byte, prefixLen int, childDirs *[]walkDirTask) []byte {
	if defaultSkipDirs[nameView] {
		return buf
	}
	if w.maxDepth > 0 || w.hasDirPrune {
		buf = append(buf[:prefixLen], nameBytes...)
		relView := unsafe.String(unsafe.SliceData(buf), len(buf))
		if w.maxDepth > 0 && relView != "" && relView != "." && strings.Count(relView, "/")+1 >= w.maxDepth {
			return buf
		}
		if w.hasDirPrune && w.ignoreGlobs.ShouldSkipDirNormalized(relView) {
			return buf
		}
	}
	childAbs := joinAbsChild(dir.abs, nameView)
	*childDirs = append(*childDirs, walkDirTask{
		abs: childAbs,
		rel: childRelFromAbs(childAbs, w.absRelStart, dir.rel, nameView),
	})
	return buf
}

func (w *walkEntriesState[T]) resolveWalkedFile(dir walkDirTask, nameView string, isSymlink bool, buf []byte) (childRel, abs string, ok bool) {
	if isSymlink {
		childRel = string(buf)
		if w.allow != nil && !w.allow(childRel) {
			return "", "", false
		}
		abs, ok = w.s.verifyWalkedRegularFile(childRel, "", fs.ModeSymlink)
		return childRel, abs, ok
	}
	if w.allow != nil {
		childRel = string(buf)
		if !w.allow(childRel) {
			return "", "", false
		}
		if w.needAbs {
			abs = joinAbsChild(dir.abs, nameView)
		}
		return childRel, abs, true
	}
	if w.needAbs {
		abs = joinAbsChild(dir.abs, nameView)
		childRel = childRelFromAbs(abs, w.absRelStart, dir.rel, nameView)
	} else {
		childRel = string(buf)
	}
	return childRel, abs, true
}

func (w *walkEntriesState[T]) scanDir(dir walkDirTask, localOut *[]T, childDirs *[]walkDirTask, relBuf *[]byte, dirBuf []byte, initCap int) {
	if w.shouldStop() {
		return
	}


	buf := (*relBuf)[:0]
	if dir.rel != "" {
		buf = append(buf, dir.rel...)
		buf = append(buf, '/')
	}
	prefixLen := len(buf)

	streamWalkDirEntries(w.s, dir.abs, dirBuf, func(nameBytes []byte, kind walkEntryKind) bool {
		if w.shouldStop() {
			return false
		}
		nameView := unsafe.String(unsafe.SliceData(nameBytes), len(nameBytes))
		if kind == walkEntryDir {
			buf = w.handleWalkDir(dir, nameBytes, nameView, buf, prefixLen, childDirs)
			return true
		}
		buf = append(buf[:prefixLen], nameBytes...)
		if len(buf) == 0 {
			return true
		}
		relView := unsafe.String(unsafe.SliceData(buf), len(buf))
		if !w.matchWalkRel(relView) {
			return true
		}
		if w.allowView != nil && !w.allowView(relView) {
			return true
		}
		childRel, abs, ok := w.resolveWalkedFile(dir, nameView, kind == walkEntrySymlink, buf)
		if !ok {
			return true
		}
		if w.collected.Add(1) > int64(w.maxFiles) {
			w.truncated.Store(true)
			w.stopped.Store(true)
			return false
		}
		if *localOut == nil {
			capHint := initCap
			if capHint <= 0 {
				capHint = min(w.maxFiles, 32)
			}
			*localOut = make([]T, 0, capHint)
		}
		*localOut = append(*localOut, w.makeItem(childRel, abs))
		return true
	})
	*relBuf = buf
}

func (w *walkEntriesState[T]) runParallel(rootSubdirs []walkDirTask, workers int, rootDirBuf []byte) [][]T {
	q := newWalkDirQueue(rootSubdirs)
	workerOuts := make([][]T, workers)
	workerInitCap := min(w.maxFiles, 128)

	runWorker := func(workerIdx int, dirBuf []byte) {
		var localOut []T
		var childDirs []walkDirTask
		relBuf := make([]byte, 0, 128)
		for {
			task, ok := q.pop()
			if !ok {
				break
			}
			childDirs = childDirs[:0]
			w.scanDir(task, &localOut, &childDirs, &relBuf, dirBuf, workerInitCap)
			q.complete(childDirs, w.stopped.Load())
		}
		workerOuts[workerIdx] = localOut
	}

	var wg sync.WaitGroup
	wg.Add(workers - 1)
	for workerIdx := 1; workerIdx < workers; workerIdx++ {
		go func(workerIdx int) {
			defer wg.Done()
			bufPtr := acquireWalkDirBuf()
			defer releaseWalkDirBuf(bufPtr)
			var dirBuf []byte
			if bufPtr != nil {
				dirBuf = *bufPtr
			}
			runWorker(workerIdx, dirBuf)
		}(workerIdx)
	}
	runWorker(0, rootDirBuf)
	wg.Wait()
	return workerOuts
}

func mergeWalkedSlices[T any](rootOut []T, workerOuts [][]T) []T {
	total := len(rootOut)
	nonEmpty := 0
	var single []T
	if len(rootOut) > 0 {
		nonEmpty++
		single = rootOut
	}
	for _, wOut := range workerOuts {
		if len(wOut) > 0 {
			total += len(wOut)
			nonEmpty++
			single = wOut
		}
	}
	if nonEmpty == 1 {
		return single
	}
	if total == 0 {
		return nil
	}
	out := make([]T, 0, total)
	out = append(out, rootOut...)
	for _, wOut := range workerOuts {
		if len(wOut) > 0 {
			out = append(out, wOut...)
		}
	}
	return out
}

func walkFiltered[T any](
	s *sandbox,
	pattern string,
	maxFiles int,
	ignore []string,
	maxDepth int,
	allowView func(relView string) bool,
	allow func(rel string) bool,
	needAbs bool,
	makeItem func(rel, abs string) T,
	sortOut func([]T),
) ([]T, bool, error) {
	if maxFiles <= 0 {
		maxFiles = 2000
	}
	if s.ctx != nil && s.ctx.Err() != nil {
		return nil, false, s.ctx.Err()
	}
	includeGlob := compileGlob(pattern)
	ignoreGlobs := compileGlobSet(ignore)
	if ignoreGlobs.MatchAll() {
		return nil, false, nil
	}

	realRoot, ok, err := s.resolveWalkRealRoot()
	if err != nil || !ok {
		return nil, false, err
	}

	// Fast path for literal file paths: avoid directory traversal completely.
	if includeGlob.Literal() != "" {
		if entry, ok := s.walkLiteralEntry(realRoot, includeGlob.Literal(), ignoreGlobs, allowView, allow); ok {
			return []T{makeItem(entry.rel, entry.abs)}, false, nil
		}
		return nil, false, nil
	}

	// Narrow traversal roots when pattern has one or more static directory prefixes.
	var initialTasks []walkDirTask
	if prefixes := includeGlob.StaticPrefixes(); len(prefixes) > 1 {
		initialTasks = make([]walkDirTask, 0, len(prefixes))
		for _, prefix := range prefixes {
			if wRoot, ok := s.narrowWalkRoot(realRoot, prefix, ignoreGlobs); ok {
				initialTasks = append(initialTasks, walkDirTask{abs: wRoot, rel: prefix})
			}
		}
		if len(initialTasks) == 0 {
			return nil, false, nil
		}
	} else {
		walkRelRoot := includeGlob.StaticPrefix()
		walkRoot, ok := s.narrowWalkRoot(realRoot, walkRelRoot, ignoreGlobs)
		if !ok {
			return nil, false, nil
		}
		initialTasks = []walkDirTask{{abs: walkRoot, rel: walkRelRoot}}
	}

	absRelStart := len(realRoot)
	if absRelStart > 0 && realRoot[absRelStart-1] != filepath.Separator {
		absRelStart++
	}
	effectiveDepth := includeGlob.MaxDepth()
	if maxDepth > 0 && (effectiveDepth <= 0 || maxDepth < effectiveDepth) {
		effectiveDepth = maxDepth
	}
	state := walkEntriesState[T]{
		s:           s,
		ctx:         s.ctx,
		includeGlob: includeGlob,
		ignoreGlobs: ignoreGlobs,
		allowView:   allowView,
		allow:       allow,
		makeItem:    makeItem,
		needAbs:     needAbs,
		hasDirPrune: ignoreGlobs.HasDirPruning(),
		maxDepth:    effectiveDepth,
		absRelStart: absRelStart,
		maxFiles:    maxFiles,
	}

	rootDirBufPtr := acquireWalkDirBuf()
	defer releaseWalkDirBuf(rootDirBufPtr)
	var rootDirBuf []byte
	if rootDirBufPtr != nil {
		rootDirBuf = *rootDirBufPtr
	}

	var rootOut []T
	var rootSubdirs []walkDirTask
	var rootRelBuf []byte
	if len(initialTasks) == 1 {
		state.scanDir(initialTasks[0], &rootOut, &rootSubdirs, &rootRelBuf, rootDirBuf, 0)
		for len(rootSubdirs) == 1 && !state.stopped.Load() {
			next := rootSubdirs[0]
			rootSubdirs[0] = walkDirTask{}
			rootSubdirs = rootSubdirs[:0]
			state.scanDir(next, &rootOut, &rootSubdirs, &rootRelBuf, rootDirBuf, 0)
		}
	} else {
		rootSubdirs = initialTasks
	}

	workers := min(runtime.GOMAXPROCS(0), maxWaveWorkers)
	var out []T

	if len(rootSubdirs) == 0 || state.stopped.Load() {
		out = rootOut
	} else if workers <= 1 {
		// Sequential fallback when only one worker is available.
		out = rootOut
		stack := rootSubdirs
		for len(stack) > 0 && !state.stopped.Load() {
			idx := len(stack) - 1
			task := stack[idx]
			stack[idx] = walkDirTask{}
			stack = stack[:idx]
			state.scanDir(task, &out, &stack, &rootRelBuf, rootDirBuf, min(maxFiles, 64))
		}
	} else {
		workerOuts := state.runParallel(rootSubdirs, workers, rootDirBuf)
		out = mergeWalkedSlices(rootOut, workerOuts)
	}

	if len(out) > 1 {
		sortOut(out)
	}
	if state.ctx != nil && state.ctx.Err() != nil {
		return out, state.truncated.Load(), state.ctx.Err()
	}
	return out, state.truncated.Load(), nil
}

// walkEntriesFiltered discovers workspace files matching pattern (and optional
// allow predicate) while pruning defaultSkipDirs, ignore patterns, and directories
// deeper than includeGlob.MaxDepth().
//
// Directories are traversed concurrently with up to maxWaveWorkers workers, so
// allow must be concurrency-safe and receives an immutable slash-normalized rel
// path. Non-truncated results are sorted and deterministic. When the match count
// exceeds maxFiles, traversal stops early and sets truncated=true; in parallel
// mode, the returned slice is a sorted subset of collected matches rather than
// guaranteeing the lexically first or same maxFiles entries across runs.
func (s *sandbox) walkEntriesFiltered(pattern string, maxFiles int, ignore []string, allow func(rel string) bool) ([]walkedFile, bool, error) {
	return walkFiltered(
		s,
		pattern,
		maxFiles,
		ignore,
		0,
		nil,
		allow,
		true,
		func(rel, abs string) walkedFile {
			return walkedFile{rel: rel, abs: abs, verified: true}
		},
		func(out []walkedFile) {
			slices.SortFunc(out, func(a, b walkedFile) int {
				return strings.Compare(a.rel, b.rel)
			})
		},
	)
}

// walkEntriesFilteredView is an internal variant of walkEntriesFiltered for
// non-retaining predicates that inspect a temporary zero-copy slash-normalized
// relative path view before allocating any path strings.
func (s *sandbox) walkEntriesFilteredView(pattern string, maxFiles int, ignore []string, allowView func(relView string) bool) ([]walkedFile, bool, error) {
	return walkFiltered(
		s,
		pattern,
		maxFiles,
		ignore,
		0,
		allowView,
		nil,
		true,
		func(rel, abs string) walkedFile {
			return walkedFile{rel: rel, abs: abs, verified: true}
		},
		func(out []walkedFile) {
			slices.SortFunc(out, func(a, b walkedFile) int {
				return strings.Compare(a.rel, b.rel)
			})
		},
	)
}

func (s *sandbox) walkFiles(pattern string, maxFiles int, ignore []string) ([]string, bool, error) {
	return s.walkFilesWithDepth(pattern, maxFiles, ignore, 0)
}

func (s *sandbox) walkFilesWithDepth(pattern string, maxFiles int, ignore []string, maxDepth int) ([]string, bool, error) {
	return walkFiltered(
		s,
		pattern,
		maxFiles,
		ignore,
		maxDepth,
		nil,
		nil,
		false,
		func(rel, _ string) string {
			return rel
		},
		slices.Sort[[]string],
	)
}
