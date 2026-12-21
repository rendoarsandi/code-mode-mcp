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
		return name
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
		info, err := os.Stat(resolvedAbs)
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

func (s *sandbox) walkLiteralEntry(realRoot, lit string, ignoreGlobs compiledGlobSet, allow func(rel string) bool) (walkedFile, bool) {
	if ignoreGlobs.matchNormalized(lit) {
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
		fi, err := os.Lstat(cur)
		if err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			return walkedFile{}, false
		}
	}
	cur = filepath.Join(cur, segs[len(segs)-1])
	fi, err := os.Lstat(cur)
	if err != nil {
		return walkedFile{}, false
	}
	abs, ok := s.verifyWalkedRegularFile(lit, cur, fi.Mode())
	if !ok {
		return walkedFile{}, false
	}
	return walkedFile{rel: lit, abs: abs, verified: true}, true
}

func narrowWalkRoot(realRoot, staticPrefix string, ignoreGlobs compiledGlobSet) (string, bool) {
	if staticPrefix == "" {
		return realRoot, true
	}
	hasDirPrune := ignoreGlobs.hasDirPruning()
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
		if hasDirPrune && ignoreGlobs.shouldSkipDirNormalized(relPrefix.String()) {
			return "", false
		}
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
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

func readWalkDirEntries(abs string) []os.DirEntry {
	f, err := os.Open(abs)
	if err != nil {
		return nil
	}
	entries, _ := f.ReadDir(-1)
	_ = f.Close()
	return entries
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
	return !w.ignoreGlobs.matchNormalized(relView) && w.includeGlob.matchNormalized(relView)
}

func (w *walkEntriesState[T]) handleWalkDir(dir walkDirTask, name string, buf []byte, prefixLen int, childDirs *[]walkDirTask) []byte {
	if defaultSkipDirs[name] {
		return buf
	}
	if w.maxDepth > 0 || w.hasDirPrune {
		buf = append(buf[:prefixLen], name...)
		relView := unsafe.String(unsafe.SliceData(buf), len(buf))
		if w.maxDepth > 0 && relView != "" && relView != "." && strings.Count(relView, "/")+1 >= w.maxDepth {
			return buf
		}
		if w.hasDirPrune && w.ignoreGlobs.shouldSkipDirNormalized(relView) {
			return buf
		}
	}
	childAbs := joinAbsChild(dir.abs, name)
	*childDirs = append(*childDirs, walkDirTask{
		abs: childAbs,
		rel: childRelFromAbs(childAbs, w.absRelStart, dir.rel, name),
	})
	return buf
}

func (w *walkEntriesState[T]) resolveWalkedFile(dir walkDirTask, name string, typ fs.FileMode, isSymlink bool, buf []byte, prefixLen int) (childRel, abs string, ok bool) {
	if isSymlink {
		if prefixLen == 0 {
			childRel = name
		} else {
			childRel = string(buf)
		}
		if w.allow != nil && !w.allow(childRel) {
			return "", "", false
		}
		abs, ok = w.s.verifyWalkedRegularFile(childRel, "", typ)
		return childRel, abs, ok
	}
	if w.needAbs {
		abs = joinAbsChild(dir.abs, name)
		childRel = childRelFromAbs(abs, w.absRelStart, dir.rel, name)
	} else if prefixLen == 0 {
		childRel = name
	} else {
		childRel = string(buf)
	}
	if w.allow != nil && !w.allow(childRel) {
		return "", "", false
	}
	return childRel, abs, true
}

func (w *walkEntriesState[T]) scanDir(dir walkDirTask, localOut *[]T, childDirs *[]walkDirTask, relBuf *[]byte, initCap int) {
	if w.shouldStop() {
		return
	}
	entries := readWalkDirEntries(dir.abs)
	if len(entries) == 0 {
		return
	}

	buf := (*relBuf)[:0]
	if dir.rel != "" {
		buf = append(buf, dir.rel...)
		buf = append(buf, '/')
	}
	prefixLen := len(buf)

	for _, d := range entries {
		if w.shouldStop() {
			break
		}
		name := d.Name()
		if d.IsDir() {
			buf = w.handleWalkDir(dir, name, buf, prefixLen, childDirs)
			continue
		}
		typ := d.Type()
		isSymlink := typ&fs.ModeSymlink != 0
		if !isSymlink && !typ.IsRegular() {
			continue
		}
		buf = append(buf[:prefixLen], name...)
		if len(buf) == 0 {
			continue
		}
		relView := unsafe.String(unsafe.SliceData(buf), len(buf))
		if !w.matchWalkRel(relView) {
			continue
		}
		childRel, abs, ok := w.resolveWalkedFile(dir, name, typ, isSymlink, buf, prefixLen)
		if !ok {
			continue
		}
		if w.collected.Add(1) > int64(w.maxFiles) {
			w.truncated.Store(true)
			w.stopped.Store(true)
			break
		}
		if *localOut == nil {
			capHint := max(initCap, min(len(entries), 256, w.maxFiles))
			*localOut = make([]T, 0, capHint)
		}
		*localOut = append(*localOut, w.makeItem(childRel, abs))
	}
	*relBuf = buf
}

func (w *walkEntriesState[T]) runParallel(rootSubdirs []walkDirTask, workers int) [][]T {
	q := newWalkDirQueue(rootSubdirs)
	workerOuts := make([][]T, workers)
	workerInitCap := min(w.maxFiles, 128)

	runWorker := func(workerIdx int) {
		var localOut []T
		var childDirs []walkDirTask
		relBuf := make([]byte, 0, 128)
		for {
			task, ok := q.pop()
			if !ok {
				break
			}
			childDirs = childDirs[:0]
			w.scanDir(task, &localOut, &childDirs, &relBuf, workerInitCap)
			q.complete(childDirs, w.stopped.Load())
		}
		workerOuts[workerIdx] = localOut
	}

	var wg sync.WaitGroup
	wg.Add(workers - 1)
	for workerIdx := 1; workerIdx < workers; workerIdx++ {
		go func(workerIdx int) {
			defer wg.Done()
			runWorker(workerIdx)
		}(workerIdx)
	}
	runWorker(0)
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

func mergeWalkedFiles(rootOut []walkedFile, workerOuts [][]walkedFile) []walkedFile {
	return mergeWalkedSlices(rootOut, workerOuts)
}

func walkFiltered[T any](
	s *sandbox,
	pattern string,
	maxFiles int,
	ignore []string,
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
	if ignoreGlobs.matchAll {
		return nil, false, nil
	}

	realRoot, ok, err := s.resolveWalkRealRoot()
	if err != nil || !ok {
		return nil, false, err
	}

	// Fast path for literal file paths: avoid directory traversal completely.
	if includeGlob.literal != "" {
		if entry, ok := s.walkLiteralEntry(realRoot, includeGlob.literal, ignoreGlobs, allow); ok {
			return []T{makeItem(entry.rel, entry.abs)}, false, nil
		}
		return nil, false, nil
	}

	// Narrow traversal root when pattern has a static directory prefix.
	walkRoot, ok := narrowWalkRoot(realRoot, includeGlob.staticPrefix, ignoreGlobs)
	if !ok {
		return nil, false, nil
	}
	walkRelRoot := includeGlob.staticPrefix

	absRelStart := len(realRoot)
	if absRelStart > 0 && realRoot[absRelStart-1] != filepath.Separator {
		absRelStart++
	}
	state := walkEntriesState[T]{
		s:           s,
		ctx:         s.ctx,
		includeGlob: includeGlob,
		ignoreGlobs: ignoreGlobs,
		allow:       allow,
		makeItem:    makeItem,
		needAbs:     needAbs,
		hasDirPrune: ignoreGlobs.hasDirPruning(),
		maxDepth:    includeGlob.maxDepth,
		absRelStart: absRelStart,
		maxFiles:    maxFiles,
	}

	var rootOut []T
	var rootSubdirs []walkDirTask
	var rootRelBuf []byte
	state.scanDir(walkDirTask{abs: walkRoot, rel: walkRelRoot}, &rootOut, &rootSubdirs, &rootRelBuf, 0)
	for len(rootSubdirs) == 1 && !state.stopped.Load() {
		next := rootSubdirs[0]
		rootSubdirs[0] = walkDirTask{}
		rootSubdirs = rootSubdirs[:0]
		state.scanDir(next, &rootOut, &rootSubdirs, &rootRelBuf, 0)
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
			state.scanDir(task, &out, &stack, &rootRelBuf, min(maxFiles, 64))
		}
	} else {
		workerOuts := state.runParallel(rootSubdirs, workers)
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
// deeper than includeGlob.maxDepth.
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

func (s *sandbox) walkFiles(pattern string, maxFiles int, ignore []string) ([]string, bool, error) {
	return walkFiltered(
		s,
		pattern,
		maxFiles,
		ignore,
		nil,
		false,
		func(rel, _ string) string {
			return rel
		},
		slices.Sort[[]string],
	)
}
