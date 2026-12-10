package main

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dop251/goja"
)

const (
	defaultSessionMax      = 16
	defaultSessionIdleTTL  = 30 * time.Minute
	defaultScratchMaxLines = 500
)

// scratchConsole stores recent debug/log output in a bounded ring buffer without bloating tool stdout.
type scratchConsole struct {
	mu       sync.Mutex
	maxLines int
	lines    []string
	dropped  int
}

func newScratchConsole(maxLines int) *scratchConsole {
	if maxLines <= 0 {
		maxLines = defaultScratchMaxLines
	}
	return &scratchConsole{
		maxLines: maxLines,
		lines:    make([]string, 0, 64),
	}
}

func (c *scratchConsole) Write(text string) {
	if text == "" {
		return
	}
	trimmed := strings.TrimRight(text, "\r\n")
	parts := strings.Split(trimmed, "\n")

	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range parts {
		if len(c.lines) >= c.maxLines {
			copy(c.lines, c.lines[1:])
			c.lines[len(c.lines)-1] = p
			c.dropped++
		} else {
			c.lines = append(c.lines, p)
		}
	}
}

func (c *scratchConsole) Tail(n int) string {
	if n <= 0 {
		n = 20
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.lines) == 0 {
		return ""
	}
	start := len(c.lines) - n
	if start < 0 {
		start = 0
	}
	return strings.Join(c.lines[start:], "\n")
}

func (c *scratchConsole) Buffer() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.lines, "\n")
}

func (c *scratchConsole) Dropped() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dropped
}

func (c *scratchConsole) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = c.lines[:0]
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
	mu        sync.Mutex
	key       string
	id        string
	readOnly  bool
	cwd       string
	vm        *goja.Runtime
	scratch   *scratchConsole
	holder    *sandboxHolder
	lastUsed  time.Time
	evalCount int
}

type sessionPool struct {
	mu          sync.Mutex
	maxSessions int
	idleTTL     time.Duration
	sessions    map[string]*vmSession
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

func (p *sessionPool) acquire(id string, readOnly bool, reset bool) *vmSession {
	key := sessionPoolKey(id, readOnly)
	now := time.Now()

	p.mu.Lock()
	defer p.mu.Unlock()

	// Evict expired idle sessions that are not currently locked.
	for k, s := range p.sessions {
		if k == key {
			continue
		}
		if now.Sub(s.lastUsed) > p.idleTTL && s.mu.TryLock() {
			s.mu.Unlock()
			delete(p.sessions, k)
		}
	}

	if existing, ok := p.sessions[key]; ok {
		existing.lastUsed = now
		if reset {
			// Wait until any in-flight call finishes before resetting, or let caller lock and reset.
			existing.mu.Lock()
			existing.cwd = ""
			existing.vm = newConfiguredVM()
			existing.scratch = newScratchConsole(defaultScratchMaxLines)
			if existing.holder != nil {
				existing.holder.set(nil)
			}
			existing.holder = &sandboxHolder{}
			existing.evalCount = 0
			existing.mu.Unlock()
		}
		return existing
	}

	// Evict least-recently-used unlocked session if at capacity.
	for len(p.sessions) >= p.maxSessions {
		var oldestKey string
		var oldestTime time.Time
		for k, s := range p.sessions {
			if !s.mu.TryLock() {
				continue
			}
			s.mu.Unlock()
			if oldestKey == "" || s.lastUsed.Before(oldestTime) {
				oldestKey = k
				oldestTime = s.lastUsed
			}
		}
		if oldestKey == "" {
			break
		}
		delete(p.sessions, oldestKey)
	}

	sess := &vmSession{
		key:      key,
		id:       id,
		readOnly: readOnly,
		vm:       newConfiguredVM(),
		scratch:  newScratchConsole(defaultScratchMaxLines),
		holder:   &sandboxHolder{},
		lastUsed: now,
	}
	p.sessions[key] = sess
	return sess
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
	if maxChars < 20 {
		maxChars = 20
	}
	if maxChars > 4000 {
		maxChars = 4000
	}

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
		maxLen := wantLen
		if candLen > maxLen {
			maxLen = candLen
		}
		if maxLen == 0 {
			continue
		}

		dist := levenshtein(wantLower, candLower)
		sim := 1.0 - float64(dist)/float64(maxLen)
		if strings.Contains(candLower, wantLower) || strings.Contains(wantLower, candLower) {
			if sim < 0.72 {
				sim = 0.72
			}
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
