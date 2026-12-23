package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"code-mode-mcp/internal/safepath"
)

func isGitMetadataPath(rel string) bool {
	start := 0
	for i := 0; i <= len(rel); i++ {
		if i == len(rel) || rel[i] == '/' || rel[i] == filepath.Separator {
			seg := rel[start:i]
			if len(seg) == 4 && strings.EqualFold(seg, ".git") {
				return true
			}
			start = i + 1
		}
	}
	return false
}

func readBoundedGitCommonDirFileDetailed(path string) (data []byte, ok bool, notExist bool) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil, false, true
	}
	data, err := readBoundedGitConfigFile(context.Background(), path, "", maxGitConfigFileBytes, nil)
	if err != nil {
		return nil, false, false
	}
	return data, true, false
}

func readBoundedGitCommonDirFile(path string) ([]byte, bool) {
	data, ok, _ := readBoundedGitCommonDirFileDetailed(path)
	return data, ok
}

func (s *sandbox) readCachedGitCommonDirFile(cleanDir string) ([]byte, bool) {
	if s.commonDirDiskCache != nil {
		if cached, hit := s.commonDirDiskCache[cleanDir]; hit {
			return cached.data, cached.ok
		}
	}
	var probe gitDirProbeLookup
	globalAllowed := s.globalGitDirProbeCacheAllowed()
	if globalAllowed {
		probe = s.lookupGlobalGitDirProbe(cleanDir)
		if probe.negMask&gitDirNegNoCommonDir != 0 {
			if s.commonDirDiskCache == nil {
				s.commonDirDiskCache = make(map[string]cachedCommonDirRead)
			}
			s.commonDirDiskCache[cleanDir] = cachedCommonDirRead{}
			return nil, false
		}
	}
	data, ok, notExist := readBoundedGitCommonDirFileDetailed(filepath.Join(cleanDir, "commondir"))
	if !ok && notExist && globalAllowed && probe.cacheable && s.globalGitDirProbeCacheAllowed() {
		globalGitDirProbes.recordNegBit(cleanDir, probe.stat, gitDirNegNoCommonDir)
		if s.lastGitDirProbePath == cleanDir {
			s.lastGitDirProbe.negMask |= gitDirNegNoCommonDir
		}
	}
	if s.commonDirDiskCache == nil {
		s.commonDirDiskCache = make(map[string]cachedCommonDirRead)
	}
	s.commonDirDiskCache[cleanDir] = cachedCommonDirRead{data: data, ok: ok}
	return data, ok
}

func (s *sandbox) resolveWorkspaceCommonDirScanRoot(boundaryRoot string) (string, workspaceCommonDirCache, bool) {
	scanRoot := boundaryRoot
	if scanRoot == "" {
		scanRoot = s.root
	}
	if scanRoot == "" {
		return "", workspaceCommonDirCache{}, false
	}
	var canonRoot string
	if gb := s.gitBoundaryRoot(); gb != "" && filepath.Clean(scanRoot) == filepath.Clean(gb) {
		canonRoot = s.canonicalGitBoundaryRoot()
	}
	if canonRoot == "" {
		var err error
		canonRoot, err = safepath.ResolveCanonicalPath(scanRoot)
		if err != nil {
			return "", workspaceCommonDirCache{root: filepath.Clean(scanRoot), truncated: true}, false
		}
	}
	return canonRoot, workspaceCommonDirCache{}, true
}

type workspaceCommonDirQueueItem struct {
	dir   string
	depth int
}

type workspaceCommonDirScanner struct {
	canonRoot      string
	maxEntries     int
	queue          []workspaceCommonDirQueueItem
	visitedCanon   map[string]bool
	seenGitDir     map[string]bool
	gitDirs        []string
	visitedEntries int
	truncated      bool
}

func newWorkspaceCommonDirScanner(canonRoot string, maxEntries int) *workspaceCommonDirScanner {
	return &workspaceCommonDirScanner{
		canonRoot:    canonRoot,
		maxEntries:   maxEntries,
		queue:        []workspaceCommonDirQueueItem{{dir: canonRoot, depth: 0}},
		visitedCanon: map[string]bool{canonRoot: true},
		seenGitDir:   make(map[string]bool),
	}
}

func (sc *workspaceCommonDirScanner) addGitDir(d string) {
	cd := filepath.Clean(d)
	if !sc.seenGitDir[cd] {
		sc.seenGitDir[cd] = true
		sc.gitDirs = append(sc.gitDirs, cd)
	}
}

func (sc *workspaceCommonDirScanner) scan() workspaceCommonDirCache {
	for len(sc.queue) > 0 && !sc.truncated {
		item := sc.queue[0]
		sc.queue = sc.queue[1:]
		sc.scanDir(item)
	}
	return workspaceCommonDirCache{
		root:      sc.canonRoot,
		gitDirs:   sc.gitDirs,
		truncated: sc.truncated,
	}
}

func (sc *workspaceCommonDirScanner) scanDir(item workspaceCommonDirQueueItem) {
	entries, err := os.ReadDir(item.dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			sc.truncated = true
		}
		return
	}
	for _, entry := range entries {
		sc.visitedEntries++
		if sc.visitedEntries > sc.maxEntries {
			sc.truncated = true
			return
		}
		sc.inspectEntry(item, entry)
	}
}

func isCommonDirFileEntry(fullPath string, entry fs.DirEntry, isSymlink bool) bool {
	if !strings.EqualFold(entry.Name(), "commondir") || entry.IsDir() {
		return false
	}
	if !isSymlink {
		return true
	}
	info, err := os.Stat(fullPath)
	return err != nil || !info.IsDir()
}

func (sc *workspaceCommonDirScanner) inspectEntry(item workspaceCommonDirQueueItem, entry fs.DirEntry) {
	fullPath := filepath.Join(item.dir, entry.Name())
	isSymlink := entry.Type()&fs.ModeSymlink != 0

	if isCommonDirFileEntry(fullPath, entry, isSymlink) {
		sc.addGitDir(item.dir)
		return
	}
	if isSymlink {
		sc.inspectSymlink(fullPath, item.depth)
		return
	}
	if entry.IsDir() {
		sc.enqueueDir(fullPath, item.depth+1)
	}
}

func (sc *workspaceCommonDirScanner) inspectSymlink(fullPath string, depth int) {
	resolved, err := safepath.ResolveCanonicalPath(fullPath)
	if err != nil {
		sc.truncated = true
		return
	}
	info, err := os.Stat(resolved)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			sc.truncated = true
		}
		return
	}
	if !info.IsDir() {
		return
	}
	// Check whether the symlinked directory itself directly contains a
	// commondir file so relative commondir targets resolve from the
	// symlink path as well as any canonical path inside canonRoot.
	if _, err := os.Lstat(filepath.Join(fullPath, "commondir")); err == nil {
		sc.addGitDir(fullPath)
	}
	if safepath.IsWithinRoot(sc.canonRoot, resolved) && !sc.visitedCanon[resolved] {
		sc.enqueueDir(resolved, depth+1)
	}
}

func (sc *workspaceCommonDirScanner) enqueueDir(dir string, nextDepth int) {
	if nextDepth > maxWorkspaceCommonDirScanDepth {
		sc.truncated = true
		return
	}
	if !sc.visitedCanon[dir] {
		sc.visitedCanon[dir] = true
		sc.queue = append(sc.queue, workspaceCommonDirQueueItem{dir: dir, depth: nextDepth})
	}
}

func (s *sandbox) scanWorkspaceCommonDirs(boundaryRoot string) workspaceCommonDirCache {
	canonRoot, fallback, ok := s.resolveWorkspaceCommonDirScanRoot(boundaryRoot)
	if !ok {
		return fallback
	}
	if s.workspaceCommonDirs != nil && s.workspaceCommonDirs.root == canonRoot {
		return *s.workspaceCommonDirs
	}

	maxEntries := s.workspaceCommonDirScanCap
	if maxEntries <= 0 {
		maxEntries = maxWorkspaceCommonDirScanEntries
	}
	cacheKey := workspaceCommonDirCacheKey{root: canonRoot, scanCap: maxEntries}
	globalCacheAllowed := !globalJobs.HasRunningJobs()
	if globalCacheAllowed {
		if cached, ok := globalWorkspaceCommonDirs.get(cacheKey); ok {
			s.workspaceCommonDirs = &cached
			return cached
		}
	}

	res := newWorkspaceCommonDirScanner(canonRoot, maxEntries).scan()
	s.workspaceCommonDirs = &res
	if globalCacheAllowed && !globalJobs.HasRunningJobs() {
		globalWorkspaceCommonDirs.put(cacheKey, res)
	}
	return res
}

func (s *sandbox) setGitLayoutBit(dir string, bit gitDirLayoutMask) {
	if s.stagedOrCommittedLayout == nil {
		s.stagedOrCommittedLayout = make(map[string]gitDirLayoutMask)
	}
	s.stagedOrCommittedLayout[dir] |= bit
}

func (s *sandbox) indexGitLayoutPathClean(cp string) {
	parent := filepath.Dir(cp)
	base := filepath.Base(cp)
	switch {
	case strings.EqualFold(base, "HEAD"):
		s.setGitLayoutBit(parent, gitLayoutHead)
	case strings.EqualFold(base, "config"):
		s.setGitLayoutBit(parent, gitLayoutConfig)
	}
	for cur := parent; ; {
		pDir := filepath.Dir(cur)
		if pDir == cur {
			break
		}
		seg := filepath.Base(cur)
		if strings.EqualFold(seg, "objects") {
			s.setGitLayoutBit(pDir, gitLayoutObjects)
		} else if strings.EqualFold(seg, "refs") || strings.EqualFold(seg, "reftable") {
			s.setGitLayoutBit(pDir, gitLayoutRefs)
		}
		cur = pDir
	}
}

func (s *sandbox) indexStagedPath(path string, data []byte, isNew bool) {
	cp := filepath.Clean(path)
	if isNew {
		s.indexGitLayoutPathClean(cp)
	}
	if strings.EqualFold(filepath.Base(cp), "commondir") {
		dir := filepath.Dir(cp)
		if s.stagedCommonDirs == nil {
			s.stagedCommonDirs = make(map[string]map[string][]byte)
		}
		if s.stagedCommonDirs[dir] == nil {
			s.stagedCommonDirs[dir] = make(map[string][]byte)
		}
		s.stagedCommonDirs[dir][cp] = data
	}
}

func (s *sandbox) indexCommittedPathWithHint(path string, knownRegular bool) {
	cp := filepath.Clean(path)
	s.indexGitLayoutPathClean(cp)
	base := filepath.Base(cp)
	isCommonDir := strings.EqualFold(base, "commondir")
	isHead := !isCommonDir && strings.EqualFold(base, "HEAD")
	isSymlink := false
	if !isCommonDir && !knownRegular {
		if info, err := os.Lstat(cp); err == nil && info.Mode()&os.ModeSymlink != 0 {
			isSymlink = true
		}
	}
	if isCommonDir {
		dir := filepath.Dir(cp)
		if s.committedCommonDirs == nil {
			s.committedCommonDirs = make(map[string]bool)
		}
		s.committedCommonDirs[dir] = true
		if s.commonDirDiskCache != nil {
			delete(s.commonDirDiskCache, dir)
		}
		s.workspaceCommonDirs = nil
		s.invalidateGlobalWorkspaceCommonDirCache(dir)
	} else if isSymlink {
		dir := filepath.Dir(cp)
		s.workspaceCommonDirs = nil
		s.invalidateGlobalWorkspaceCommonDirCache(dir)
	}
	touchesCommonEntry := pathTouchesGitCommonEntry(cp)
	if s.commonDirEntriesDiskCache != nil && (isSymlink || touchesCommonEntry) {
		s.commonDirEntriesDiskCache = nil
	}
	if isCommonDir || isHead || isSymlink || touchesCommonEntry {
		s.invalidateGitDirProbeCachesForPath(cp, isHead, isSymlink, touchesCommonEntry)
	}
}

func pathTouchesGitCommonEntry(cp string) bool {
	base := filepath.Base(cp)
	if strings.EqualFold(base, "config") ||
		strings.EqualFold(base, "objects") ||
		strings.EqualFold(base, "refs") ||
		strings.EqualFold(base, "reftable") {
		return true
	}
	for cur := filepath.Dir(cp); ; {
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		seg := filepath.Base(cur)
		if strings.EqualFold(seg, "objects") ||
			strings.EqualFold(seg, "refs") ||
			strings.EqualFold(seg, "reftable") {
			return true
		}
		cur = parent
	}
}

func dirHasGitHeadOnDiskDetailed(dir string) (hasHead bool, notExist bool) {
	headPath := filepath.Join(dir, "HEAD")
	info, err := os.Lstat(headPath)
	if err != nil {
		return false, errors.Is(err, os.ErrNotExist)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		sinfo, serr := os.Stat(headPath)
		return serr == nil && !sinfo.IsDir(), false
	}
	return !info.IsDir(), false
}

func (s *sandbox) dirHasGitHeadOnDiskCached(dir string) bool {
	cleanDir := filepath.Clean(dir)
	if s.committedDataDisabled {
		hasHead, _ := dirHasGitHeadOnDiskDetailed(cleanDir)
		return hasHead
	}
	if s.gitDirHeadDiskCache != nil {
		if cached, hit := s.gitDirHeadDiskCache[cleanDir]; hit {
			return cached
		}
	}
	var probe gitDirProbeLookup
	globalAllowed := s.globalGitDirProbeCacheAllowed()
	if globalAllowed {
		probe = s.lookupGlobalGitDirProbe(cleanDir)
		if probe.negMask&gitDirNegNoHead != 0 {
			if s.gitDirHeadDiskCache == nil {
				s.gitDirHeadDiskCache = make(map[string]bool)
			}
			s.gitDirHeadDiskCache[cleanDir] = false
			return false
		}
	}
	hasHead, notExist := dirHasGitHeadOnDiskDetailed(cleanDir)
	if !hasHead && notExist && globalAllowed && probe.cacheable && s.globalGitDirProbeCacheAllowed() {
		globalGitDirProbes.recordNegBit(cleanDir, probe.stat, gitDirNegNoHead)
		if s.lastGitDirProbePath == cleanDir {
			s.lastGitDirProbe.negMask |= gitDirNegNoHead
		}
	}
	if s.gitDirHeadDiskCache == nil {
		s.gitDirHeadDiskCache = make(map[string]bool)
	}
	s.gitDirHeadDiskCache[cleanDir] = hasHead
	return hasHead
}

func (s *sandbox) dirHasGitCommonEntriesOnDiskCached(cleanDir string) bool {
	if s.committedDataDisabled {
		return dirHasGitCommonEntriesOnDisk(cleanDir)
	}
	if s.commonDirEntriesDiskCache != nil {
		if cached, hit := s.commonDirEntriesDiskCache[cleanDir]; hit {
			return cached
		}
	}
	var probe gitDirProbeLookup
	globalAllowed := s.globalGitDirProbeCacheAllowed()
	if globalAllowed {
		probe = s.lookupGlobalGitDirProbe(cleanDir)
		if probe.negMask&gitDirNegNoCommonEntries != 0 {
			if s.commonDirEntriesDiskCache == nil {
				s.commonDirEntriesDiskCache = make(map[string]bool)
			}
			s.commonDirEntriesDiskCache[cleanDir] = false
			return false
		}
	}
	res, allNotExist := dirHasGitCommonEntriesOnDiskDetailed(cleanDir)
	if !res && allNotExist && globalAllowed && probe.cacheable && s.globalGitDirProbeCacheAllowed() {
		globalGitDirProbes.recordNegBit(cleanDir, probe.stat, gitDirNegNoCommonEntries)
		if s.lastGitDirProbePath == cleanDir {
			s.lastGitDirProbe.negMask |= gitDirNegNoCommonEntries
		}
	}
	if s.commonDirEntriesDiskCache == nil {
		s.commonDirEntriesDiskCache = make(map[string]bool)
	}
	s.commonDirEntriesDiskCache[cleanDir] = res
	return res
}

func dirHasGitCommonEntriesOnDiskDetailed(dir string) (hasEntries bool, allNotExist bool) {
	allNotExist = true
	for _, entry := range [...]struct {
		name      string
		expectDir bool
	}{
		{name: "objects", expectDir: true},
		{name: "refs", expectDir: true},
		{name: "reftable", expectDir: true},
		{name: "config", expectDir: false},
	} {
		p := filepath.Join(dir, entry.name)
		info, err := os.Lstat(p)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				allNotExist = false
			}
			continue
		}
		allNotExist = false
		if info.Mode()&os.ModeSymlink != 0 {
			sinfo, serr := os.Stat(p)
			if serr == nil && sinfo.IsDir() == entry.expectDir {
				return true, false
			}
			continue
		}
		if info.IsDir() == entry.expectDir {
			return true, false
		}
	}
	return false, allNotExist
}

func dirHasGitCommonEntriesOnDisk(dir string) bool {
	hasEntries, _ := dirHasGitCommonEntriesOnDiskDetailed(dir)
	return hasEntries
}

func resolveGitCommonDirFromBytes(dir string, raw []byte, hasStagedEntries func(commonDir string) bool) (string, bool) {
	commonRel := strings.TrimSpace(string(raw))
	if commonRel == "" || strings.ContainsAny(commonRel, "\x00\n\r") {
		return "", false
	}
	cleanDir := filepath.Clean(dir)
	var commonDir string
	if filepath.IsAbs(commonRel) {
		commonDir = filepath.Clean(commonRel)
	} else {
		commonDir = filepath.Clean(filepath.Join(cleanDir, commonRel))
	}
	if commonDir == "" {
		return "", false
	}

	resolvedCommon, rerr := safepath.ResolveCanonicalPath(commonDir)
	if rerr != nil {
		resolvedCommon = commonDir
	}

	info, err := os.Stat(resolvedCommon)
	if err == nil {
		if !info.IsDir() {
			return "", false
		}
		if dirHasGitCommonEntriesOnDisk(resolvedCommon) || (hasStagedEntries != nil && (hasStagedEntries(resolvedCommon) || hasStagedEntries(commonDir))) {
			return resolvedCommon, true
		}
		return "", false
	}
	if errors.Is(err, os.ErrNotExist) && hasStagedEntries != nil && (hasStagedEntries(resolvedCommon) || hasStagedEntries(commonDir)) {
		return resolvedCommon, true
	}
	return "", false
}

func resolveGitCommonDir(dir string) (string, bool) {
	raw, ok := readBoundedGitCommonDirFile(filepath.Join(filepath.Clean(dir), "commondir"))
	if !ok {
		return "", false
	}
	return resolveGitCommonDirFromBytes(dir, raw, nil)
}

func classifyGitMetadataSegment(first string, hasSlash bool) (isSensitive, isLayout bool) {
	isSensitive = (!hasSlash && (strings.EqualFold(first, "config") || strings.EqualFold(first, "config.worktree") || strings.EqualFold(first, "commondir") || strings.EqualFold(first, "HEAD"))) ||
		strings.EqualFold(first, "hooks") ||
		(hasSlash && strings.EqualFold(first, "info"))
	isLayout = hasSlash && (strings.EqualFold(first, "objects") || strings.EqualFold(first, "refs") || strings.EqualFold(first, "reftable"))
	return isSensitive, isLayout
}

func classifyGitMetadataTarget(baseDir, target string) (isSensitive, isLayout bool, first string, hasSlash bool) {
	rel, err := filepath.Rel(baseDir, target)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return false, false, "", false
	}
	relSlash := filepath.ToSlash(rel)
	first, _, hasSlash = strings.Cut(relSlash, "/")
	isSensitive, isLayout = classifyGitMetadataSegment(first, hasSlash)
	return isSensitive, isLayout, first, hasSlash
}

func (s *sandbox) stagedOrCommittedGitLayout(dir string) (head, cfg, objects, refs bool) {
	mask := s.stagedOrCommittedLayout[filepath.Clean(dir)]
	return mask&gitLayoutHead != 0,
		mask&gitLayoutConfig != 0,
		mask&gitLayoutObjects != 0,
		mask&gitLayoutRefs != 0
}

func (s *sandbox) hasStagedGitCommonEntries(commonDir, target string) bool {
	_, stCfg, stObjects, stRefs := s.stagedOrCommittedGitLayout(commonDir)
	if stCfg || stObjects || stRefs {
		return true
	}
	_, _, first, hasSlash := classifyGitMetadataTarget(commonDir, target)
	return (!hasSlash && strings.EqualFold(first, "config")) ||
		(hasSlash && (strings.EqualFold(first, "objects") || strings.EqualFold(first, "refs") || strings.EqualFold(first, "reftable")))
}

func (s *sandbox) resolveGitCommonDirsForTarget(gitDir, target string, pendingData []byte) []string {
	return s.resolveGitCommonDirsForTargetClean(filepath.Clean(gitDir), target, pendingData)
}

func (s *sandbox) resolveGitCommonDirsForTargetClean(cleanGitDir, target string, pendingData []byte) []string {
	var out []string
	var hasStagedCommonEntries func(commonDir string) bool
	ensureHasStaged := func() func(commonDir string) bool {
		if hasStagedCommonEntries == nil {
			hasStagedCommonEntries = func(commonDir string) bool {
				return s.hasStagedGitCommonEntries(commonDir, target)
			}
		}
		return hasStagedCommonEntries
	}
	add := func(cd string) {
		if cd == "" || slices.Contains(out, cd) {
			return
		}
		out = append(out, cd)
	}

	// Prefer staged commondir content if present; otherwise read from disk
	// (which also covers committedOnDisk writes).
	if stagedEntries := s.stagedCommonDirs[cleanGitDir]; len(stagedEntries) > 0 {
		hasStaged := ensureHasStaged()
		for _, data := range stagedEntries {
			if cd, ok := resolveGitCommonDirFromBytes(cleanGitDir, data, hasStaged); ok {
				add(cd)
			}
		}
	} else if raw, ok := s.readCachedGitCommonDirFile(cleanGitDir); ok {
		if cd, ok := resolveGitCommonDirFromBytes(cleanGitDir, raw, ensureHasStaged()); ok {
			add(cd)
		}
	}

	// Also evaluate pending write content when writing commondir itself so
	// non-atomic writes completing a bare layout are blocked before hitting disk.
	if pendingData != nil && strings.EqualFold(filepath.Base(target), "commondir") && filepath.Dir(target) == cleanGitDir {
		if cd, ok := resolveGitCommonDirFromBytes(cleanGitDir, pendingData, ensureHasStaged()); ok {
			add(cd)
		}
	}
	return out
}

func (s *sandbox) isBareGitLayoutForTarget(gitDir, commonDir, target string) bool {
	stHead, _, stObjects, _ := s.stagedOrCommittedGitLayout(gitDir)
	_, _, firstGit, hasSlashGit := classifyGitMetadataTarget(gitDir, target)

	hasHead := stHead || (!hasSlashGit && strings.EqualFold(firstGit, "HEAD"))
	if !hasHead {
		hasHead = s.dirHasGitHeadOnDiskCached(gitDir)
	}
	if !hasHead {
		return false
	}

	hasObjects := stObjects || (hasSlashGit && strings.EqualFold(firstGit, "objects"))
	if !hasObjects {
		if info, err := os.Stat(filepath.Join(gitDir, "objects")); err == nil && info.IsDir() {
			hasObjects = true
		}
	}

	if !hasObjects && commonDir != "" && commonDir != filepath.Clean(gitDir) {
		_, _, cstObjects, _ := s.stagedOrCommittedGitLayout(commonDir)
		_, _, firstCommon, hasSlashCommon := classifyGitMetadataTarget(commonDir, target)
		hasObjects = cstObjects || (hasSlashCommon && strings.EqualFold(firstCommon, "objects"))
		if !hasObjects {
			if info, err := os.Stat(filepath.Join(commonDir, "objects")); err == nil && info.IsDir() {
				hasObjects = true
			}
		}
	}

	return hasHead && hasObjects
}

func (s *sandbox) isDirectBareGitMetadataWrite(dir, target, first string, hasSlash bool, commonDirs []string) bool {
	// Block dormant commondir writes alongside HEAD (and HEAD writes alongside
	// commondir) even when the commondir target does not exist yet, so scripts
	// cannot plant non-sibling commondir pointers in one call to bypass checks
	// in a later call.
	if !hasSlash && strings.EqualFold(first, "commondir") {
		stHead, _, _, _ := s.stagedOrCommittedGitLayout(dir)
		if stHead || s.dirHasGitHeadOnDiskCached(dir) {
			return true
		}
	}
	if !hasSlash && strings.EqualFold(first, "HEAD") {
		cleanDir := filepath.Clean(dir)
		if len(s.stagedCommonDirs[cleanDir]) > 0 {
			return true
		}
		if _, ok := s.readCachedGitCommonDirFile(cleanDir); ok {
			return true
		}
	}
	if s.isBareGitLayoutForTarget(dir, "", target) {
		return true
	}
	for _, cd := range commonDirs {
		if s.isBareGitLayoutForTarget(dir, cd, target) {
			return true
		}
	}
	return false
}

func (s *sandbox) hasGitCommonDirLayoutOnDiskOrStaged(cleanDir, canonCleanDir string) bool {
	_, _, stObjects, stRefs := s.stagedOrCommittedGitLayout(cleanDir)
	if stObjects || stRefs {
		return true
	}
	if canonCleanDir != cleanDir {
		_, _, cObjects, cRefs := s.stagedOrCommittedGitLayout(canonCleanDir)
		if cObjects || cRefs {
			return true
		}
	}
	for _, name := range []string{"objects", "refs", "reftable"} {
		if info, err := os.Stat(filepath.Join(cleanDir, name)); err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

func (s *sandbox) isReferencedGitCommonDirWrite(dir, target, boundaryRoot string, isSens bool, pendingData []byte) bool {
	cleanDir := filepath.Clean(dir)
	var (
		canonCleanDir string
		canonResolved bool
	)
	resolveCanonCleanDir := func() string {
		if canonResolved {
			return canonCleanDir
		}
		canonResolved = true
		var (
			resolved string
			err      error
		)
		if s.realRoot != "" {
			resolved, err = safepath.ResolveCanonicalPathWithCache(s.realRoot, cleanDir, &s.dirCache)
		} else {
			resolved, err = safepath.ResolveCanonicalPath(cleanDir)
		}
		if err != nil {
			canonCleanDir = cleanDir
		} else {
			canonCleanDir = resolved
		}
		return canonCleanDir
	}
	checkCandidateGitDir := func(candGitDir string) bool {
		for _, cd := range s.resolveGitCommonDirsForTarget(candGitDir, target, pendingData) {
			if (cd == cleanDir || cd == resolveCanonCleanDir()) && s.isBareGitLayoutForTarget(candGitDir, cleanDir, target) {
				return true
			}
		}
		return false
	}
	for candGitDir := range s.stagedCommonDirs {
		if checkCandidateGitDir(candGitDir) {
			return true
		}
	}
	for candGitDir := range s.committedCommonDirs {
		if checkCandidateGitDir(candGitDir) {
			return true
		}
	}

	canBeCommonDir := s.hasStagedGitCommonEntries(cleanDir, target) || s.dirHasGitCommonEntriesOnDiskCached(cleanDir)
	if !canBeCommonDir && len(s.stagedOrCommittedLayout) > 0 {
		if canon := resolveCanonCleanDir(); canon != cleanDir {
			canBeCommonDir = s.hasStagedGitCommonEntries(canon, target) || s.dirHasGitCommonEntriesOnDiskCached(canon)
		}
	}
	if !canBeCommonDir {
		return false
	}

	scan := s.scanWorkspaceCommonDirs(boundaryRoot)
	for _, candGitDir := range scan.gitDirs {
		if candGitDir == cleanDir || candGitDir == resolveCanonCleanDir() {
			continue
		}
		if checkCandidateGitDir(candGitDir) {
			return true
		}
	}
	if scan.truncated && isSens {
		canon := cleanDir
		if len(s.stagedOrCommittedLayout) > 0 {
			canon = resolveCanonCleanDir()
		}
		return s.hasGitCommonDirLayoutOnDiskOrStaged(cleanDir, canon)
	}
	return false
}

func clampBareGitStopRoot(stopRoot string) string {
	clamped := stopRoot
	for cur := stopRoot; ; {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clamped
		}
		if isSens, isLay := classifyGitMetadataSegment(filepath.Base(cur), true); isSens || isLay {
			clamped = parent
		}
		cur = parent
	}
}

func (s *sandbox) isBareGitMetadataWriteWithData(abs string, pendingData []byte) bool {
	if abs == "" {
		return false
	}
	target := filepath.Clean(abs)
	boundaryRoot := s.gitBoundaryRoot()
	stopRoot := ""
	if boundaryRoot != "" {
		if canonBoundary := s.canonicalGitBoundaryRoot(); canonBoundary != "" && safepath.IsWithinRoot(canonBoundary, target) {
			stopRoot = canonBoundary
		} else if cleanBoundary := filepath.Clean(boundaryRoot); safepath.IsWithinRoot(cleanBoundary, target) {
			stopRoot = cleanBoundary
		}
	}
	if stopRoot != "" {
		stopRoot = clampBareGitStopRoot(stopRoot)
	}
	child := target
	dir := filepath.Dir(target)
	hasSlash := false
	for {
		var (
			isSens, isLay bool
			first         string
		)
		if dir != child {
			first = filepath.Base(child)
			isSens, isLay = classifyGitMetadataSegment(first, hasSlash)
		}
		commonDirs := s.resolveGitCommonDirsForTargetClean(dir, target, pendingData)

		// 1. Target is a direct sensitive/layout path under dir.
		if (isSens || isLay) && s.isDirectBareGitMetadataWrite(dir, target, first, hasSlash, commonDirs) {
			return true
		}

		// 2. Ancestor dir has a commondir whose resolved target contains target.
		for _, cd := range commonDirs {
			cSens, cLay, _, _ := classifyGitMetadataTarget(cd, target)
			if (cSens || cLay) && s.isBareGitLayoutForTarget(dir, cd, target) {
				return true
			}
		}

		// 3. Target is a sensitive/layout path inside dir acting as a commondir
		// referenced by a staged/committed or workspace gitDir (e.g. ../b/sub).
		if (isSens || isLay) && s.isReferencedGitCommonDirWrite(dir, target, boundaryRoot, isSens, pendingData) {
			return true
		}

		if stopRoot != "" && dir == stopRoot {
			return false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		child = dir
		dir = parent
		hasSlash = true
	}
}
