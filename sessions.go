package main

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/dop251/goja"
)

const (
	defaultSessionMax          = 16
	defaultSessionIdleTTL      = 30 * time.Minute
	defaultScratchMaxLines     = 500
	defaultScratchMaxLineBytes = 16 * 1024
	defaultScratchMaxBytes     = 256 * 1024
)

// scratchConsole stores recent debug/log output in a bounded ring buffer without bloating tool stdout.
type scratchConsole struct {
	mu           sync.Mutex
	maxLines     int
	maxLineBytes int
	maxBytes     int
	lines        []string
	head         int // index of oldest active line in lines
	count        int // number of active lines stored in lines
	totalBytes   int // sum of len(line) across active lines
	dropped      int
}

func newScratchConsole(maxLines int) *scratchConsole {
	return newScratchConsoleWithLimits(maxLines, defaultScratchMaxLineBytes, defaultScratchMaxBytes)
}

func newScratchConsoleWithLimits(maxLines, maxLineBytes, maxBytes int) *scratchConsole {
	if maxLines <= 0 {
		maxLines = defaultScratchMaxLines
	}
	if maxLineBytes <= 0 {
		maxLineBytes = defaultScratchMaxLineBytes
	}
	if maxBytes <= 0 {
		maxBytes = defaultScratchMaxBytes
	}
	return &scratchConsole{
		maxLines:     maxLines,
		maxLineBytes: maxLineBytes,
		maxBytes:     maxBytes,
	}
}

func (c *scratchConsole) clampLine(line string, forceClone bool) string {
	if len(line) > c.maxLineBytes {
		return strings.Clone(trimUTF8Prefix(line, c.maxLineBytes))
	}
	if forceClone && len(line) > 0 {
		return strings.Clone(line)
	}
	return line
}

func (c *scratchConsole) evictOldestLocked() {
	if c.count == 0 {
		return
	}
	c.totalBytes -= len(c.lines[c.head])
	c.lines[c.head] = ""
	c.head++
	if c.head == len(c.lines) {
		c.head = 0
	}
	c.count--
	c.dropped++
}

func (c *scratchConsole) pushLocked(line string) {
	if c.lines == nil {
		c.lines = make([]string, 0, min(c.maxLines, 64))
	}
	if len(c.lines) < c.maxLines {
		c.lines = append(c.lines, line)
		c.count++
		c.totalBytes += len(line)
	} else {
		if c.count == c.maxLines {
			c.evictOldestLocked()
		}
		idx := (c.head + c.count) % len(c.lines)
		c.lines[idx] = line
		c.count++
		c.totalBytes += len(line)
	}
	for c.count > 1 && c.totalBytes > c.maxBytes {
		c.evictOldestLocked()
	}
}

func (c *scratchConsole) Write(text string) {
	if text == "" {
		return
	}
	trimmed := strings.TrimRight(text, "\r\n")

	// Fast path for single-line inputs (including newline-only inputs trimmed to "").
	if strings.IndexByte(trimmed, '\n') < 0 {
		line := c.clampLine(trimmed, len(text)-len(trimmed) > 2)
		c.mu.Lock()
		c.pushLocked(line)
		c.mu.Unlock()
		return
	}

	// Count lines outside the lock. c.maxLines, c.maxLineBytes, and c.maxBytes are immutable after construction.
	lineCount := strings.Count(trimmed, "\n") + 1
	if lineCount >= c.maxLines {
		start := 0
		if lineCount > c.maxLines {
			pos := len(trimmed)
			for remaining := c.maxLines; remaining > 0; remaining-- {
				idx := strings.LastIndexByte(trimmed[:pos], '\n')
				if idx < 0 {
					pos = 0
					break
				}
				pos = idx
			}
			start = pos + 1
		}
		tail := trimmed[start:]

		// Walk backwards from the end of tail to keep only the newest lines that fit in c.maxBytes
		// (always keeping at least the final clamped line).
		keptCount := 0
		keptBytes := 0
		keepStart := len(tail)
		end := len(tail)
		for {
			idx := strings.LastIndexByte(tail[:end], '\n')
			raw := tail[idx+1 : end]
			lineLen := len(trimUTF8Prefix(raw, c.maxLineBytes))
			if keptCount > 0 && keptBytes+lineLen > c.maxBytes {
				break
			}
			keptBytes += lineLen
			keptCount++
			keepStart = idx + 1
			if idx < 0 {
				break
			}
			end = idx
		}

		c.mu.Lock()
		prevCount := c.count
		clear(c.lines)
		if cap(c.lines) < keptCount {
			c.lines = make([]string, keptCount, min(c.maxLines, max(keptCount, 64)))
		} else {
			c.lines = c.lines[:keptCount]
		}
		rest := tail[keepStart:]
		for i := range keptCount {
			if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
				c.lines[i] = c.clampLine(rest[:nl], true)
				rest = rest[nl+1:]
			} else {
				c.lines[i] = c.clampLine(rest, true)
				break
			}
		}
		c.head = 0
		c.count = keptCount
		c.totalBytes = keptBytes
		c.dropped += prevCount + lineCount - keptCount
		c.mu.Unlock()
		return
	}

	c.mu.Lock()
	rest := trimmed
	for {
		nl := strings.IndexByte(rest, '\n')
		if nl < 0 {
			c.pushLocked(c.clampLine(rest, true))
			break
		}
		c.pushLocked(c.clampLine(rest[:nl], true))
		rest = rest[nl+1:]
	}
	c.mu.Unlock()
}

func (c *scratchConsole) joinLastLocked(n int) string {
	total := c.count
	if total == 0 || n <= 0 {
		return ""
	}
	n = min(n, total)
	ringLen := len(c.lines)
	startIdx := (c.head + total - n) % ringLen
	if n == 1 {
		return c.lines[startIdx]
	}

	firstLen := min(n, ringLen-startIdx)
	secondLen := n - firstLen

	size := n - 1
	for _, s := range c.lines[startIdx : startIdx+firstLen] {
		size += len(s)
	}
	for _, s := range c.lines[:secondLen] {
		size += len(s)
	}

	var b strings.Builder
	b.Grow(size)
	for i, s := range c.lines[startIdx : startIdx+firstLen] {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(s)
	}
	for _, s := range c.lines[:secondLen] {
		b.WriteByte('\n')
		b.WriteString(s)
	}
	return b.String()
}

func (c *scratchConsole) Tail(n int) string {
	if n <= 0 {
		n = 20
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.joinLastLocked(n)
}

func (c *scratchConsole) Buffer() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.joinLastLocked(c.count)
}

func (c *scratchConsole) Dropped() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dropped
}

func (c *scratchConsole) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.lines)
	c.lines = c.lines[:0]
	c.head = 0
	c.count = 0
	c.totalBytes = 0
	c.dropped = 0
}

// sandboxHolder holds the currently active per-invocation sandbox for a Goja VM.
// All host API closures dereference the active sandbox through this holder on every call
// so closures saved across turns always enforce the current turn's policy and workspace root.
type sandboxHolder struct {
	active *sandbox
}

func (h *sandboxHolder) set(sb *sandbox) {
	if h != nil {
		h.active = sb
	}
}

func (h *sandboxHolder) require(vm *goja.Runtime) *sandbox {
	if h == nil || h.active == nil {
		panic(vm.NewGoError(errors.New("host API called outside an active sandbox invocation")))
	}
	return h.active
}

// vmSession holds a persistent Goja runtime and its scratch console for stateful multi-turn calls.
type vmSession struct {
	mu               sync.Mutex
	cwd              string
	cwdSnap          atomic.Pointer[string]
	vm               *goja.Runtime
	scratch          *scratchConsole
	holder           *sandboxHolder
	zipCache         *zipArchiveCache
	boundFilesGlobal bool
	hostAPIsBound    bool
	boundReadOnly    bool
	boundAllowShell  bool
	boundNetEnabled  bool
	dollarFn         goja.Value
	lastUsed         time.Time
	evalCount        int
}

func (s *vmSession) closeLocked() {
	if s.zipCache != nil {
		s.zipCache.closeAll()
		s.zipCache = nil
	}
}

func (s *vmSession) close() {
	s.mu.Lock()
	s.closeLocked()
	s.mu.Unlock()
}

type sessionPool struct {
	mu          sync.Mutex
	maxSessions int
	idleTTL     time.Duration
	sessions    map[string]*vmSession
	newVM       func() *goja.Runtime // optional override for tests; defaults to newConfiguredVM
}

func (p *sessionPool) createVM() *goja.Runtime {
	if p.newVM != nil {
		return p.newVM()
	}
	return newConfiguredVM()
}

var globalSessionPool = newSessionPool(defaultSessionMax, defaultSessionIdleTTL)

func newSessionPool(maxSessions int, idleTTL time.Duration) *sessionPool {
	return &sessionPool{
		maxSessions: maxSessions,
		idleTTL:     idleTTL,
		sessions:    make(map[string]*vmSession),
	}
}

func sessionPoolKey(id string, readOnly bool) string {
	if readOnly {
		return "ro:" + id
	}
	return "rw:" + id
}

func newConfiguredVM() *goja.Runtime {
	vm := goja.New()
	vm.SetFieldNameMapper(goja.TagFieldNameMapper("json", true))
	return vm
}

func (s *vmSession) setCwd(dir string) {
	s.cwd = dir
	if dir == "" {
		s.cwdSnap.Store(nil)
		return
	}
	cp := dir
	s.cwdSnap.Store(&cp)
}

func (s *vmSession) getCwdSnap() string {
	if p := s.cwdSnap.Load(); p != nil {
		return *p
	}
	return ""
}

// peekCwd returns the sticky cwd for a session without creating, evicting,
// resetting, or locking the session VM. When readOnly is true and no read-only
// session cwd is present, it falls back to the matching read-write session so
// code_read({ outputId, sessionId }) can continue a code_exec output.
func (p *sessionPool) peekCwd(id string, readOnly bool) string {
	if id == "" {
		return ""
	}
	p.mu.Lock()
	s := p.sessions[sessionPoolKey(id, readOnly)]
	var fallback *vmSession
	if readOnly {
		fallback = p.sessions[sessionPoolKey(id, false)]
	}
	p.mu.Unlock()
	if s != nil {
		if cwd := s.getCwdSnap(); cwd != "" {
			return cwd
		}
	}
	if fallback != nil {
		return fallback.getCwdSnap()
	}
	return ""
}

func (p *sessionPool) acquire(id string, readOnly bool, reset bool) *vmSession {
	key := sessionPoolKey(id, readOnly)
	now := time.Now()

	var evicted []*vmSession
	defer func() {
		for _, s := range evicted {
			s.close()
		}
	}()

	p.mu.Lock()

	// Evict expired idle sessions that are not currently locked.
	for k, s := range p.sessions {
		if k == key {
			continue
		}
		if s.mu.TryLock() {
			expired := now.Sub(s.lastUsed) > p.idleTTL
			s.mu.Unlock()
			if expired {
				delete(p.sessions, k)
				evicted = append(evicted, s)
			}
		}
	}

	if existing, ok := p.sessions[key]; ok {
		if !reset && existing.mu.TryLock() {
			existing.lastUsed = now
			existing.mu.Unlock()
		}
		p.mu.Unlock()
		if reset {
			// Wait until any in-flight call on this session finishes without holding p.mu.
			existing.mu.Lock()
			existing.closeLocked()
			existing.setCwd("")
			existing.vm = p.createVM()
			existing.scratch = newScratchConsole(defaultScratchMaxLines)
			if existing.holder != nil {
				existing.holder.set(nil)
			}
			existing.holder = &sandboxHolder{}
			existing.boundFilesGlobal = false
			existing.hostAPIsBound = false
			existing.boundReadOnly = false
			existing.boundAllowShell = false
			existing.boundNetEnabled = false
			existing.dollarFn = nil
			existing.evalCount = 0
			existing.lastUsed = now
			existing.mu.Unlock()
		}
		return existing
	}

	// Evict least-recently-used unlocked session if at capacity.
	for len(p.sessions) >= p.maxSessions {
		var oldestKey string
		var oldestSess *vmSession
		var oldestTime time.Time
		for k, s := range p.sessions {
			if !s.mu.TryLock() {
				continue
			}
			lu := s.lastUsed
			s.mu.Unlock()
			if oldestKey == "" || lu.Before(oldestTime) {
				oldestKey = k
				oldestSess = s
				oldestTime = lu
			}
		}
		if oldestKey == "" {
			break
		}
		delete(p.sessions, oldestKey)
		evicted = append(evicted, oldestSess)
	}

	// Reserve the session entry under p.mu and lock sess.mu before releasing p.mu
	// so VM and scratchConsole initialization runs concurrently across distinct sessions
	// while any concurrent caller on the same key serializes on sess.mu.
	sess := &vmSession{
		lastUsed: now,
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	p.sessions[key] = sess
	p.mu.Unlock()

	sess.vm = p.createVM()
	sess.scratch = newScratchConsole(defaultScratchMaxLines)
	sess.holder = &sandboxHolder{}
	return sess
}

func (p *sessionPool) closeAll() {
	p.mu.Lock()
	sessions := make([]*vmSession, 0, len(p.sessions))
	for k, s := range p.sessions {
		sessions = append(sessions, s)
		delete(p.sessions, k)
	}
	p.mu.Unlock()
	for _, s := range sessions {
		s.close()
	}
}

func truncPreviewRunes(s string, maxChars int) string {
	r := []rune(s)
	if len(r) <= maxChars {
		return s
	}
	return string(r[:maxChars]) + fmt.Sprintf("... [+%d chars]", len(r)-maxChars)
}

// previewJSVal formats a JS value (or shell result object) into a bounded, readable preview string.
func previewJSVal(v goja.Value, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 200
	}
	maxChars = min(max(maxChars, 20), 4000)

	if v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
		if obj, ok := v.(*goja.Object); ok && obj.ClassName() == "Object" {
			stdoutVal := obj.Get("stdout")
			codeVal := obj.Get("code")
			if stdoutVal != nil && !goja.IsUndefined(stdoutVal) && codeVal != nil && !goja.IsUndefined(codeVal) {
				stdoutStr := stdoutVal.String()
				stderrStr := ""
				if ev := obj.Get("stderr"); ev != nil && !goja.IsUndefined(ev) && !goja.IsNull(ev) {
					stderrStr = ev.String()
				}
				body := stdoutStr
				if strings.TrimSpace(body) == "" && strings.TrimSpace(stderrStr) != "" {
					body = stderrStr
				}
				prefix := fmt.Sprintf("[code=%d, stdout=%dB] ", codeVal.ToInteger(), len(stdoutStr))
				return prefix + truncPreviewRunes(strings.TrimSpace(body), maxChars)
			}
		}
	}

	return truncPreviewRunes(formatJSVal(v), maxChars)
}

// findClosestLineHint returns a concise hint pointing to the closest matching line when fs.edit misses.
func findClosestLineHint(content string, target string) string {
	var want string
	for _, line := range strings.Split(strings.ReplaceAll(target, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if t != "" {
			want = t
			break
		}
	}
	if want == "" {
		return ""
	}
	if utf8.RuneCountInString(want) > 160 {
		r := []rune(want)
		want = string(r[:160])
	}
	wantLower := strings.ToLower(want)
	wantLen := utf8.RuneCountInString(wantLower)

	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if len(lines) > 10000 {
		return ""
	}

	bestLine := 0
	bestText := ""
	bestSim := 0.0

	for idx, raw := range lines {
		cand := strings.TrimSpace(raw)
		if cand == "" {
			continue
		}
		candCmp := cand
		if utf8.RuneCountInString(candCmp) > 160 {
			r := []rune(candCmp)
			candCmp = string(r[:160])
		}
		candLower := strings.ToLower(candCmp)
		candLen := utf8.RuneCountInString(candLower)
		maxLen := max(wantLen, candLen)
		if maxLen == 0 {
			continue
		}

		dist := levenshtein(wantLower, candLower)
		sim := 1.0 - float64(dist)/float64(maxLen)
		if strings.Contains(candLower, wantLower) || strings.Contains(wantLower, candLower) {
			sim = max(sim, 0.72)
		}
		if sim > bestSim {
			bestSim = sim
			bestLine = idx + 1
			bestText = cand
		}
	}

	if bestSim < 0.45 || bestLine == 0 {
		return ""
	}
	snip := bestText
	if r := []rune(snip); len(r) > 70 {
		snip = string(r[:70]) + "..."
	}
	return fmt.Sprintf("; closest match at line %d: %q", bestLine, snip)
}
