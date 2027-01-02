package main

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"code-mode-mcp/internal/safepath"

	"github.com/dop251/goja"
)

const (
	defaultSessionMax          = 16
	defaultSessionIdleTTL      = 30 * time.Minute
	defaultScratchMaxLines     = 500
	defaultScratchMaxLineBytes = 16 * 1024
	defaultScratchMaxBytes     = 256 * 1024
	defaultCleanVMPoolSize     = 6
)

// scratchConsole stores recent debug/log output in a bounded ring buffer without bloating tool stdout.
type scratchConsole struct {
	mu           sync.Mutex
	maxLines     int
	maxLineBytes int
	maxBytes     int
	lines        []string
	head         int // index of oldest active line
	count        int // number of active lines (0 <= count <= len(lines) <= maxLines)
	totalBytes   int // sum of byte lengths of active lines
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

func (c *scratchConsole) normalizeLine(line string, detach bool) string {
	if len(line) > c.maxLineBytes {
		return strings.Clone(trimUTF8Prefix(line, c.maxLineBytes))
	}
	if detach && len(line) > 0 {
		return strings.Clone(line)
	}
	return line
}

func (c *scratchConsole) evictOldestLocked() {
	c.totalBytes -= len(c.lines[c.head])
	c.lines[c.head] = ""
	c.count--
	c.dropped++
	if c.count == 0 {
		c.head = 0
		c.lines = c.lines[:0]
		return
	}
	c.head++
	if c.head == len(c.lines) {
		c.head = 0
	}
}

func (c *scratchConsole) pushLocked(line string) {
	line = c.normalizeLine(line, false)
	if c.lines == nil {
		c.lines = make([]string, 0, min(c.maxLines, 64))
	}
	if c.count == c.maxLines {
		c.evictOldestLocked()
	}
	for c.count > 0 && c.totalBytes+len(line) > c.maxBytes {
		c.evictOldestLocked()
	}
	if len(c.lines) < c.maxLines {
		c.lines = append(c.lines, line)
	} else {
		tail := (c.head + c.count) % c.maxLines
		c.lines[tail] = line
	}
	c.count++
	c.totalBytes += len(line)
}

func scanScratchSuffix(s string, maxLines, maxLineBytes, maxBytes int) (start, keptCount, keptBytes int) {
	end := len(s)
	for keptCount < maxLines {
		nl := strings.LastIndexByte(s[:end], '\n')
		lineStart := nl + 1
		line := s[lineStart:end]
		if len(line) > maxLineBytes {
			line = trimUTF8Prefix(line, maxLineBytes)
		}
		if keptCount > 0 && keptBytes+len(line) > maxBytes {
			break
		}
		keptBytes += len(line)
		keptCount++
		start = lineStart
		if nl < 0 {
			break
		}
		end = nl
	}
	return start, keptCount, keptBytes
}

func (c *scratchConsole) Write(text string) {
	if text == "" {
		return
	}
	trimmed := strings.TrimRight(text, "\r\n")

	// Fast path for single-line inputs (including newline-only inputs trimmed to "").
	if strings.IndexByte(trimmed, '\n') < 0 {
		line := c.normalizeLine(trimmed, len(text) > c.maxLineBytes)
		c.mu.Lock()
		c.pushLocked(line)
		c.mu.Unlock()
		return
	}

	// Count lines outside the lock. c.maxLines/c.maxLineBytes/c.maxBytes are immutable after construction.
	lineCount := strings.Count(trimmed, "\n") + 1
	if lineCount >= c.maxLines || len(trimmed) > c.maxBytes {
		start, keptCount, keptBytes := scanScratchSuffix(trimmed, c.maxLines, c.maxLineBytes, c.maxBytes)
		if lineCount >= c.maxLines || keptCount < lineCount {
			tail := trimmed[start:]

			c.mu.Lock()
			prevCount := c.count
			if cap(c.lines) < keptCount {
				c.lines = make([]string, keptCount)
			} else {
				if len(c.lines) > keptCount {
					clear(c.lines[keptCount:])
				}
				c.lines = c.lines[:keptCount]
			}
			rest := tail
			for i := range keptCount {
				var line string
				if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
					line = rest[:nl]
					rest = rest[nl+1:]
				} else {
					line = rest
				}
				c.lines[i] = c.normalizeLine(line, true)
			}
			c.head = 0
			c.count = keptCount
			c.totalBytes = keptBytes
			c.dropped += prevCount + lineCount - keptCount
			c.mu.Unlock()
			return
		}
	}

	c.mu.Lock()
	rest := trimmed
	for {
		nl := strings.IndexByte(rest, '\n')
		if nl < 0 {
			c.pushLocked(c.normalizeLine(rest, true))
			break
		}
		c.pushLocked(c.normalizeLine(rest[:nl], true))
		rest = rest[nl+1:]
	}
	c.mu.Unlock()
}

// scratchLineStream streams arbitrarily large console arguments into scratchConsole
// without allocating a full joined line copy in Go memory.
type scratchLineStream struct {
	c           *scratchConsole
	cur         strings.Builder
	curFull     bool
	sawAny      bool
	pendingCRs  int
	pendingNLs  int
}

func (c *scratchConsole) newLineStream() scratchLineStream {
	return scratchLineStream{c: c}
}

func (s *scratchLineStream) appendToCur(seg string) {
	if s.curFull || len(seg) == 0 {
		return
	}
	rem := s.c.maxLineBytes - s.cur.Len()
	if rem <= 0 {
		s.curFull = true
		return
	}
	if len(seg) <= rem {
		s.cur.WriteString(seg)
		return
	}
	s.cur.WriteString(trimUTF8Prefix(seg, rem))
	s.curFull = true
}

func (s *scratchLineStream) flushPendingTrail() {
	if s.pendingCRs == 0 && s.pendingNLs == 0 {
		return
	}
	if s.pendingNLs == 0 {
		// Trailing '\r' before more content on the same line.
		for s.pendingCRs > 0 && !s.curFull {
			s.appendToCur("\r")
			s.pendingCRs--
		}
		s.pendingCRs = 0
		return
	}
	// Earlier '\n' characters were NOT at the very end of the text, so flush them.
	// Flush current line (plus any CRs that preceded the first NL? TrimRight only strips trailing \r\n at end of entire text).
	s.c.mu.Lock()
	s.c.pushLocked(s.c.normalizeLine(s.cur.String(), true))
	s.cur.Reset()
	s.curFull = false
	for i := 1; i < s.pendingNLs; i++ {
		s.c.pushLocked("")
	}
	s.c.mu.Unlock()
	s.pendingCRs = 0
	s.pendingNLs = 0
}

func (s *scratchLineStream) WriteChunk(chunk string) {
	if chunk == "" {
		return
	}
	s.sawAny = true
	rest := chunk
	for len(rest) > 0 {
		nl := strings.IndexByte(rest, '\n')
		if nl < 0 {
			// Check for trailing '\r' in this chunk so trailing "\r\n" across chunks is trimmed.
			trimEnd := len(rest)
			for trimEnd > 0 && rest[trimEnd-1] == '\r' {
				trimEnd--
			}
			if trimEnd > 0 {
				s.flushPendingTrail()
				s.appendToCur(rest[:trimEnd])
			}
			s.pendingCRs += len(rest) - trimEnd
			return
		}
		seg := rest[:nl]
		// Strip trailing '\r' only if they are part of a trailing \r\n run; wait until we know if more non-CR/NL content follows.
		if len(seg) > 0 {
			nonCR := len(seg)
			for nonCR > 0 && seg[nonCR-1] == '\r' {
				nonCR--
			}
			if nonCR > 0 {
				s.flushPendingTrail()
				s.appendToCur(seg[:nonCR])
				for j := nonCR; j < len(seg); j++ {
					s.appendToCur("\r")
				}
			}
		}
		s.pendingNLs++
		rest = rest[nl+1:]
	}
}

func (s *scratchLineStream) Flush() {
	if !s.sawAny {
		return
	}
	// Trailing pendingCRs and pendingNLs are discarded, matching strings.TrimRight(text, "\r\n").
	line := s.cur.String()
	s.cur.Reset()
	s.curFull = false
	s.pendingCRs = 0
	s.pendingNLs = 0
	s.c.mu.Lock()
	s.c.pushLocked(s.c.normalizeLine(line, true))
	s.c.mu.Unlock()
}

func (c *scratchConsole) joinLastLocked(n int) string {
	total := c.count
	if total == 0 || n <= 0 {
		return ""
	}
	bufLen := len(c.lines)
	n = min(n, total)
	startIdx := (c.head + total - n) % bufLen
	if n == 1 {
		return c.lines[startIdx]
	}

	firstLen := min(n, bufLen-startIdx)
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
	mu                      sync.Mutex
	id                      string
	readOnly                bool
	cwd                     string
	cwdSnap                 atomic.Pointer[string]
	cwdCleared              atomic.Bool
	cachedRawConfiguredRoot string
	cachedConfiguredRoot    string
	cachedAbsRoot           string
	pinnedRoot              *safepath.Root
	vm                      *goja.Runtime
	budget                  *vmRegExpBudget
	scratch                 *scratchConsole
	holder                  *sandboxHolder
	zipCache                *zipArchiveCache
	boundFilesGlobal        bool
	hostAPIsBound           bool
	boundReadOnly           bool
	boundAllowShell         bool
	boundNetEnabled         bool
	dollarFn                goja.Value
	shAPI                   *lazyHostAPI
	lastUsed                time.Time
	evalCount               int
}

func (s *vmSession) clearPinnedRootLocked() {
	if s.pinnedRoot != nil {
		_ = s.pinnedRoot.Close()
		s.pinnedRoot = nil
	}
	s.cachedRawConfiguredRoot = ""
	s.cachedConfiguredRoot = ""
	s.cachedAbsRoot = ""
}

func (s *vmSession) closeLocked() {
	if s.zipCache != nil {
		s.zipCache.closeAll()
		s.zipCache = nil
	}
	s.clearPinnedRootLocked()
}

func (s *vmSession) resetLocked(createVM func() (*goja.Runtime, *vmRegExpBudget), now time.Time) {
	s.closeLocked()
	s.setCwd("")
	s.vm, s.budget = createVM()
	s.scratch = newScratchConsole(defaultScratchMaxLines)
	if s.holder != nil {
		s.holder.set(nil)
	}
	s.holder = &sandboxHolder{}
	s.boundFilesGlobal = false
	s.hostAPIsBound = false
	s.boundReadOnly = false
	s.boundAllowShell = false
	s.boundNetEnabled = false
	s.dollarFn = nil
	s.shAPI = nil
	s.evalCount = 0
	s.lastUsed = now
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
	sessionCwds map[string]string // logical sessionId -> sticky canonical cwd shared across ro/rw VMs
	newVM       func() *goja.Runtime // optional override for tests; defaults to newConfiguredVM
}

func (p *sessionPool) createVMWithBudget() (*goja.Runtime, *vmRegExpBudget) {
	if p.newVM != nil {
		return p.newVM(), nil
	}
	return newBaselineVMWithBudget()
}

var globalSessionPool = newSessionPool(defaultSessionMax, defaultSessionIdleTTL)

func newSessionPool(maxSessions int, idleTTL time.Duration) *sessionPool {
	return &sessionPool{
		maxSessions: maxSessions,
		idleTTL:     idleTTL,
		sessions:    make(map[string]*vmSession),
		sessionCwds: make(map[string]string),
	}
}

func sessionPoolKey(id string, readOnly bool) string {
	if readOnly {
		return "ro:" + id
	}
	return "rw:" + id
}

// newBaselineVMWithBudget constructs a fresh Goja runtime with mandatory
// baseline hardening (String.prototype and Array.prototype allocation caps).
// Optional hardening groups (JSON, TypedArray/ArrayBuffer, RegExp) are loaded
// on demand by ensureHardening before script execution.
func newBaselineVMWithBudget() (*goja.Runtime, *vmRegExpBudget) {
	vm := goja.New()
	vm.SetFieldNameMapper(goja.TagFieldNameMapper("json", true))
	budget := newVMRegExpBudget()
	budget.maxAllocBytes = defaultMaxJSAllocBytes
	installBaselineAllocLimits(vm, defaultMaxJSAllocBytes, budget)
	budget.baselineDone = true
	return vm, budget
}

func newConfiguredVMWithBudget() (*goja.Runtime, *vmRegExpBudget) {
	vm, budget := newBaselineVMWithBudget()
	ensureHardening(vm, budget, hardeningAll)
	return vm, budget
}

func newConfiguredVM() *goja.Runtime {
	vm, _ := newConfiguredVMWithBudget()
	return vm
}

// cleanVMPool maintains a small bounded buffer of fresh, pre-hardened Goja VMs
// for stateless code_read/code_exec turns. VMs are never returned to this pool
// after execution; a single lazily-started background worker replenishes slots
// off the request critical path.
type pooledCleanVM struct {
	vm     *goja.Runtime
	budget *vmRegExpBudget
}

type cleanVMPool struct {
	capacity int
	newVM    func() *goja.Runtime // optional override for tests; defaults to newConfiguredVMWithBudget

	vms     chan pooledCleanVM
	notify  chan struct{}
	running atomic.Bool

	mu       sync.Mutex
	started  bool
	stopping bool
	stopCh   chan struct{}
	doneCh   chan struct{}
}

var globalCleanVMPool = newCleanVMPool(defaultCleanVMPoolSize)

func newCleanVMPool(capacity int) *cleanVMPool {
	p := &cleanVMPool{
		capacity: capacity,
	}
	if capacity > 0 {
		p.vms = make(chan pooledCleanVM, capacity)
		p.notify = make(chan struct{}, 1)
	}
	return p
}

func (p *cleanVMPool) createVMWithBudget() pooledCleanVM {
	if p.newVM != nil {
		return pooledCleanVM{vm: p.newVM()}
	}
	vm, budget := newBaselineVMWithBudget()
	return pooledCleanVM{vm: vm, budget: budget}
}

func (p *cleanVMPool) start() {
	if p.capacity <= 0 {
		return
	}
	p.mu.Lock()
	if p.started || p.stopping {
		p.mu.Unlock()
		return
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	p.stopCh = stopCh
	p.doneCh = doneCh
	p.started = true
	p.running.Store(true)
	go p.refillLoop(stopCh, doneCh)
	p.mu.Unlock()
}

func (p *cleanVMPool) triggerRefill() {
	if p.notify == nil {
		return
	}
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *cleanVMPool) refillLoop(stopCh <-chan struct{}, doneCh chan struct{}) {
	defer close(doneCh)
	for {
		for len(p.vms) < p.capacity {
			select {
			case <-stopCh:
				return
			default:
			}
			entry := p.createVMWithBudget()
			select {
			case <-stopCh:
				return
			default:
			}
			select {
			case <-stopCh:
				return
			case p.vms <- entry:
			}
		}
		select {
		case <-stopCh:
			return
		case <-p.notify:
		}
	}
}

// acquire returns a fresh, pre-hardened Goja runtime without blocking and
// signals the background refiller immediately.
// When the pool is empty, it falls back immediately to synchronous creation.
func (p *cleanVMPool) acquire() *goja.Runtime {
	vm := p.acquireWithoutNotify()
	p.triggerRefill()
	return vm
}

// acquireWithoutNotify pops a fresh, pre-hardened Goja runtime without blocking
// (falling back synchronously when empty) and lazily starts the background
// refiller on first use, letting callers defer triggerRefill until turn end so
// background VM construction does not contend with the active request.
func (p *cleanVMPool) acquireWithoutNotify() *goja.Runtime {
	vm, _ := p.acquireWithBudgetWithoutNotify()
	return vm
}

func (p *cleanVMPool) acquireWithBudgetWithoutNotify() (*goja.Runtime, *vmRegExpBudget) {
	if p.capacity <= 0 {
		entry := p.createVMWithBudget()
		return entry.vm, entry.budget
	}
	if !p.running.Load() {
		p.start()
	}
	select {
	case entry := <-p.vms:
		return entry.vm, entry.budget
	default:
		entry := p.createVMWithBudget()
		return entry.vm, entry.budget
	}
}

func (p *cleanVMPool) drainBuffered() {
	if p.vms == nil {
		return
	}
	for {
		select {
		case <-p.vms:
		default:
			return
		}
	}
}

func (p *cleanVMPool) len() int {
	if p.vms == nil {
		return 0
	}
	return len(p.vms)
}

// close stops the background refiller goroutine (if running), waits for it to
// exit, and drains any idle buffered VMs so tests and server exit leak zero
// goroutines or heap. Subsequent acquire calls lazily restart the refiller.
func (p *cleanVMPool) close() {
	p.mu.Lock()
	if !p.started {
		if p.stopping {
			doneCh := p.doneCh
			p.mu.Unlock()
			<-doneCh
			p.drainBuffered()
			return
		}
		p.mu.Unlock()
		p.drainBuffered()
		return
	}
	stopCh := p.stopCh
	doneCh := p.doneCh
	p.started = false
	p.stopping = true
	p.running.Store(false)
	close(stopCh)
	p.mu.Unlock()

	<-doneCh
	p.drainBuffered()

	p.mu.Lock()
	p.stopping = false
	p.stopCh = nil
	p.doneCh = nil
	p.mu.Unlock()
}

func (s *vmSession) setCwd(dir string) {
	s.cwdCleared.Store(false)
	if dir != "" && s.cwd == dir && s.cwdSnap.Load() != nil {
		return
	}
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

func (p *sessionPool) getSessionCwd(id string) string {
	if id == "" {
		return ""
	}
	p.mu.Lock()
	cwd := p.sessionCwds[id]
	p.mu.Unlock()
	return cwd
}

func (p *sessionPool) setSessionCwd(id, dir string) {
	if id == "" {
		return
	}
	p.mu.Lock()
	if dir == "" {
		delete(p.sessionCwds, id)
	} else {
		if p.sessionCwds == nil {
			p.sessionCwds = make(map[string]string)
		}
		p.sessionCwds[id] = dir
	}
	p.mu.Unlock()
}

func (p *sessionPool) pruneSessionCwdLocked(id string) {
	if id == "" {
		return
	}
	if _, hasRO := p.sessions[sessionPoolKey(id, true)]; hasRO {
		return
	}
	if _, hasRW := p.sessions[sessionPoolKey(id, false)]; hasRW {
		return
	}
	delete(p.sessionCwds, id)
}

// peekCwd returns the sticky cwd for a session without creating, evicting,
// resetting, or locking the session VM. Sticky cwd is shared across code_read
// and code_exec for the same logical sessionId.
func (p *sessionPool) peekCwd(id string, readOnly bool) string {
	if id == "" {
		return ""
	}
	p.mu.Lock()
	shared := p.sessionCwds[id]
	s := p.sessions[sessionPoolKey(id, readOnly)]
	sibling := p.sessions[sessionPoolKey(id, !readOnly)]
	p.mu.Unlock()
	if shared != "" {
		return shared
	}
	if s != nil {
		if cwd := s.getCwdSnap(); cwd != "" {
			return cwd
		}
	}
	if sibling != nil {
		return sibling.getCwdSnap()
	}
	return ""
}

func (p *sessionPool) acquire(id string, readOnly bool, reset bool) *vmSession {
	key := sessionPoolKey(id, readOnly)
	now := time.Now()

	killSessionID := ""
	if reset && !readOnly && id != "" {
		killSessionID = id
	}
	var evicted []*vmSession
	defer func() {
		for _, s := range evicted {
			s.close()
			if !s.readOnly && s.id != "" {
				globalJobs.KillBySession(s.id)
			}
		}
		if killSessionID != "" {
			globalJobs.KillBySession(killSessionID)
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
				p.pruneSessionCwdLocked(s.id)
				evicted = append(evicted, s)
			}
		}
	}

	if reset && id != "" {
		delete(p.sessionCwds, id)
		if sibling, ok := p.sessions[sessionPoolKey(id, !readOnly)]; ok && sibling != nil {
			sibling.cwdSnap.Store(nil)
			sibling.cwdCleared.Store(true)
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
			existing.resetLocked(p.createVMWithBudget, now)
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
		p.pruneSessionCwdLocked(oldestSess.id)
		evicted = append(evicted, oldestSess)
	}

	// Reserve the session entry under p.mu and lock sess.mu before releasing p.mu
	// so VM and scratchConsole initialization runs concurrently across distinct sessions
	// while any concurrent caller on the same key serializes on sess.mu.
	sess := &vmSession{
		id:       id,
		readOnly: readOnly,
		lastUsed: now,
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	p.sessions[key] = sess
	p.mu.Unlock()

	sess.vm, sess.budget = p.createVMWithBudget()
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
	clear(p.sessionCwds)
	p.mu.Unlock()
	for _, s := range sessions {
		s.close()
		if !s.readOnly && s.id != "" {
			globalJobs.KillBySession(s.id)
		}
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
