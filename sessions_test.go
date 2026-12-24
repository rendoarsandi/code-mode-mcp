package main

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/dop251/goja"
)

func TestScratchConsoleEmptyAndNewlineOnlyWrites(t *testing.T) {
	sc := newScratchConsole(5)

	// Empty writes are no-ops.
	sc.Write("")
	if got := sc.Buffer(); got != "" {
		t.Fatalf("expected empty buffer after empty write, got %q", got)
	}
	if got := sc.Tail(5); got != "" {
		t.Fatalf("expected empty tail after empty write, got %q", got)
	}
	if got := sc.Dropped(); got != 0 {
		t.Fatalf("expected 0 dropped, got %d", got)
	}

	// Newline-only writes trim to "" and append one empty line each.
	sc.Write("\n")
	sc.Write("\r\n\n")
	if got := sc.Buffer(); got != "\n" {
		t.Fatalf("expected two empty lines joined as %q, got %q", "\n", got)
	}
	sc.Write("after")
	if got := sc.Buffer(); got != "\n\nafter" {
		t.Fatalf("expected %q, got %q", "\n\nafter", got)
	}
	if got := sc.Dropped(); got != 0 {
		t.Fatalf("expected 0 dropped, got %d", got)
	}
}

func TestScratchConsoleDefaultMaxLines(t *testing.T) {
	sc := newScratchConsole(0)
	if sc.maxLines != defaultScratchMaxLines {
		t.Fatalf("expected default maxLines %d, got %d", defaultScratchMaxLines, sc.maxLines)
	}
	scNeg := newScratchConsole(-10)
	if scNeg.maxLines != defaultScratchMaxLines {
		t.Fatalf("expected default maxLines %d for negative input, got %d", defaultScratchMaxLines, scNeg.maxLines)
	}
}

func TestScratchConsoleWraparoundAndTail(t *testing.T) {
	sc := newScratchConsole(5)

	for i := 1; i <= 8; i++ {
		sc.Write(fmt.Sprintf("line-%d\n", i))
	}

	wantBuf := "line-4\nline-5\nline-6\nline-7\nline-8"
	if got := sc.Buffer(); got != wantBuf {
		t.Fatalf("Buffer() = %q, want %q", got, wantBuf)
	}
	if got := sc.Dropped(); got != 3 {
		t.Fatalf("Dropped() = %d, want 3", got)
	}

	// Tail across wrap boundary, within single segment, single line, and exceeding maxLines.
	cases := []struct {
		n    int
		want string
	}{
		{1, "line-8"},
		{2, "line-7\nline-8"},
		{3, "line-6\nline-7\nline-8"},
		{4, "line-5\nline-6\nline-7\nline-8"},
		{5, wantBuf},
		{10, wantBuf},
		{0, wantBuf},  // n <= 0 defaults to 20, clamped to 5
		{-3, wantBuf}, // n <= 0 defaults to 20, clamped to 5
	}
	for _, tc := range cases {
		if got := sc.Tail(tc.n); got != tc.want {
			t.Errorf("Tail(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}
}

func TestScratchConsoleTailDefault20(t *testing.T) {
	sc := newScratchConsole(30)
	for i := 1; i <= 25; i++ {
		sc.Write(fmt.Sprintf("L%d", i))
	}
	want := make([]string, 0, 20)
	for i := 6; i <= 25; i++ {
		want = append(want, fmt.Sprintf("L%d", i))
	}
	wantStr := strings.Join(want, "\n")
	if got := sc.Tail(0); got != wantStr {
		t.Fatalf("Tail(0) = %q, want %q", got, wantStr)
	}
	if got := sc.Tail(-5); got != wantStr {
		t.Fatalf("Tail(-5) = %q, want %q", got, wantStr)
	}
}

func TestScratchConsoleMultiLineOverflowsAndDropped(t *testing.T) {
	sc := newScratchConsole(4)

	// Partial fill (2 lines).
	sc.Write("a\nb\n")
	if got := sc.Buffer(); got != "a\nb" {
		t.Fatalf("Buffer() = %q, want %q", got, "a\nb")
	}
	if got := sc.Dropped(); got != 0 {
		t.Fatalf("Dropped() = %d, want 0", got)
	}

	// Multi-line write with lineCount < maxLines causing wraparound (2 + 3 = 5 -> 1 dropped).
	sc.Write("c\nd\ne\r\n")
	if got := sc.Buffer(); got != "b\nc\nd\ne" {
		t.Fatalf("Buffer() = %q, want %q", got, "b\nc\nd\ne")
	}
	if got := sc.Dropped(); got != 1 {
		t.Fatalf("Dropped() = %d, want 1", got)
	}

	// Multi-line write with lineCount == maxLines (4 existing + 4 new -> 4 more dropped, total 5).
	sc.Write("f\ng\nh\ni")
	if got := sc.Buffer(); got != "f\ng\nh\ni" {
		t.Fatalf("Buffer() = %q, want %q", got, "f\ng\nh\ni")
	}
	if got := sc.Dropped(); got != 5 {
		t.Fatalf("Dropped() = %d, want 5", got)
	}

	// Multi-line write with lineCount > maxLines (4 existing + 7 new -> 7 more dropped, total 12).
	sc.Write("j\nk\nl\nm\nn\no\np\n\n")
	if got := sc.Buffer(); got != "m\nn\no\np" {
		t.Fatalf("Buffer() = %q, want %q", got, "m\nn\no\np")
	}
	if got := sc.Dropped(); got != 12 {
		t.Fatalf("Dropped() = %d, want 12", got)
	}

	// Subsequent single-line write wraps cleanly from head == 0.
	sc.Write("q")
	if got := sc.Buffer(); got != "n\no\np\nq" {
		t.Fatalf("Buffer() = %q, want %q", got, "n\no\np\nq")
	}
	if got := sc.Dropped(); got != 13 {
		t.Fatalf("Dropped() = %d, want 13", got)
	}
}

func TestScratchConsoleMultiLineExactAndOverflowFromEmpty(t *testing.T) {
	// Exact capacity write from empty should drop 0.
	sc1 := newScratchConsole(3)
	sc1.Write("1\n2\n3")
	if got := sc1.Buffer(); got != "1\n2\n3" {
		t.Fatalf("Buffer() = %q, want %q", got, "1\n2\n3")
	}
	if got := sc1.Dropped(); got != 0 {
		t.Fatalf("Dropped() = %d, want 0", got)
	}

	// Overflow write from empty with empty inner lines.
	sc2 := newScratchConsole(3)
	sc2.Write("\n\na\n\nb")
	if got := sc2.Buffer(); got != "a\n\nb" {
		t.Fatalf("Buffer() = %q, want %q", got, "a\n\nb")
	}
	if got := sc2.Dropped(); got != 2 {
		t.Fatalf("Dropped() = %d, want 2", got)
	}

	// maxLines == 1 edge case.
	sc3 := newScratchConsole(1)
	sc3.Write("first")
	sc3.Write("second\nthird")
	if got := sc3.Buffer(); got != "third" {
		t.Fatalf("Buffer() = %q, want %q", got, "third")
	}
	if got := sc3.Dropped(); got != 2 {
		t.Fatalf("Dropped() = %d, want 2", got)
	}
}

func TestScratchConsoleClearAndReuse(t *testing.T) {
	sc := newScratchConsole(4)
	for i := 1; i <= 6; i++ {
		sc.Write(fmt.Sprintf("old-%d", i))
	}
	if sc.Dropped() != 2 {
		t.Fatalf("expected 2 dropped before Clear, got %d", sc.Dropped())
	}

	sc.Clear()
	if got := sc.Buffer(); got != "" {
		t.Fatalf("expected empty buffer after Clear, got %q", got)
	}
	if got := sc.Tail(4); got != "" {
		t.Fatalf("expected empty tail after Clear, got %q", got)
	}
	if got := sc.Dropped(); got != 0 {
		t.Fatalf("expected 0 dropped after Clear, got %d", got)
	}

	// Reuse after Clear should append from index 0 and wrap normally.
	sc.Write("new-1")
	sc.Write("new-2")
	if got := sc.Buffer(); got != "new-1\nnew-2" {
		t.Fatalf("Buffer() after Clear reuse = %q, want %q", got, "new-1\nnew-2")
	}
	sc.Write("new-3\nnew-4\nnew-5")
	if got := sc.Buffer(); got != "new-2\nnew-3\nnew-4\nnew-5" {
		t.Fatalf("Buffer() after wrap post-Clear = %q, want %q", got, "new-2\nnew-3\nnew-4\nnew-5")
	}
	if got := sc.Dropped(); got != 1 {
		t.Fatalf("Dropped() after wrap post-Clear = %d, want 1", got)
	}
}

func TestScratchConsoleConcurrentAccess(t *testing.T) {
	sc := newScratchConsole(50)
	var wg sync.WaitGroup

	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				switch i % 4 {
				case 0:
					sc.Write(fmt.Sprintf("g%d-line-%d", id, i))
				case 1:
					sc.Write(fmt.Sprintf("g%d-m1-%d\ng%d-m2-%d\n", id, i, id, i))
				case 2:
					_ = sc.Tail(10)
					_ = sc.Buffer()
					_ = sc.Dropped()
				case 3:
					if i%40 == 3 {
						sc.Clear()
					}
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestScratchConsoleLazyAllocation(t *testing.T) {
	sc := newScratchConsole(100)
	if sc.lines != nil || cap(sc.lines) != 0 {
		t.Fatalf("expected nil/0-cap lines after newScratchConsole, got len=%d cap=%d", len(sc.lines), cap(sc.lines))
	}

	// Non-writing operations and empty writes must not allocate backing slice.
	sc.Write("")
	if got := sc.Tail(10); got != "" {
		t.Fatalf("Tail on fresh console = %q, want empty", got)
	}
	if got := sc.Buffer(); got != "" {
		t.Fatalf("Buffer on fresh console = %q, want empty", got)
	}
	if got := sc.Dropped(); got != 0 {
		t.Fatalf("Dropped on fresh console = %d, want 0", got)
	}
	sc.Clear()
	if sc.lines != nil || cap(sc.lines) != 0 {
		t.Fatalf("expected lines to remain nil/0-cap before first non-empty Write, got len=%d cap=%d", len(sc.lines), cap(sc.lines))
	}

	// First non-empty Write allocates lazily up to min(maxLines, 64).
	sc.Write("first")
	if sc.lines == nil || len(sc.lines) != 1 || cap(sc.lines) != 64 {
		t.Fatalf("expected len=1 cap=64 after first Write, got len=%d cap=%d", len(sc.lines), cap(sc.lines))
	}
	if got := sc.Buffer(); got != "first" {
		t.Fatalf("Buffer() = %q, want %q", got, "first")
	}

	// Small maxLines caps initial lazy capacity to maxLines.
	scSmall := newScratchConsole(10)
	if scSmall.lines != nil {
		t.Fatalf("expected nil lines on newScratchConsole(10)")
	}
	scSmall.Write("x")
	if len(scSmall.lines) != 1 || cap(scSmall.lines) != 10 {
		t.Fatalf("expected len=1 cap=10, got len=%d cap=%d", len(scSmall.lines), cap(scSmall.lines))
	}

	// Multi-line overflow as the very first Write on a nil-lines console.
	scOverflow := newScratchConsole(4)
	scOverflow.Write("a\nb\nc\nd\ne")
	if got := scOverflow.Buffer(); got != "b\nc\nd\ne" {
		t.Fatalf("Buffer() = %q, want %q", got, "b\nc\nd\ne")
	}
	if got := scOverflow.Dropped(); got != 1 {
		t.Fatalf("Dropped() = %d, want 1", got)
	}
}

func TestSessionPoolConcurrentAcquireDoesNotSerializeVMCreation(t *testing.T) {
	pool := newSessionPool(8, time.Minute)

	enteredFirst := make(chan struct{})
	enteredSecond := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	calls := 0

	pool.newVM = func() *goja.Runtime {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		switch n {
		case 1:
			close(enteredFirst)
			<-release
		case 2:
			close(enteredSecond)
			close(release)
		}
		return newConfiguredVM()
	}

	var sessA, sessB *vmSession
	doneA := make(chan struct{})
	doneB := make(chan struct{})

	go func() {
		sessA = pool.acquire("distinct-a", true, false)
		close(doneA)
	}()

	select {
	case <-enteredFirst:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first acquire to enter newVM")
	}

	// While first acquire is blocked inside newVM, a second acquire for a distinct
	// session ID must also enter newVM concurrently instead of blocking on pool.mu.
	go func() {
		sessB = pool.acquire("distinct-b", true, false)
		close(doneB)
	}()

	select {
	case <-enteredSecond:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("second acquire on distinct session ID was blocked by first acquire's newVM")
	}

	<-doneA
	<-doneB

	if sessA == nil || sessB == nil || sessA == sessB {
		t.Fatalf("expected two distinct non-nil sessions, got A=%v B=%v", sessA, sessB)
	}
	for name, s := range map[string]*vmSession{"A": sessA, "B": sessB} {
		s.mu.Lock()
		if s.vm == nil || s.scratch == nil || s.holder == nil {
			s.mu.Unlock()
			t.Fatalf("session %s was not fully initialized: vm=%v scratch=%v holder=%v", name, s.vm, s.scratch, s.holder)
		}
		s.mu.Unlock()
	}

	// Verify concurrent acquire on the SAME session ID serializes initialization via sess.mu.
	sameEntered := make(chan struct{})
	sameRelease := make(chan struct{})
	pool.newVM = func() *goja.Runtime {
		close(sameEntered)
		<-sameRelease
		return newConfiguredVM()
	}

	var s1, s2 *vmSession
	s1Done := make(chan struct{})
	go func() {
		s1 = pool.acquire("same-id", false, false)
		close(s1Done)
	}()

	<-sameEntered

	s2Done := make(chan struct{})
	go func() {
		s2 = pool.acquire("same-id", false, false)
		s2.mu.Lock()
		if s2.vm == nil || s2.scratch == nil || s2.holder == nil {
			t.Errorf("concurrent same-id caller observed uninitialized session under sess.mu")
		}
		s2.mu.Unlock()
		close(s2Done)
	}()

	close(sameRelease)
	<-s1Done
	<-s2Done
	if s1 != s2 {
		t.Fatalf("expected same session pointer for same-id, got %p vs %p", s1, s2)
	}
}

func TestSessionPoolResetClearsBindingState(t *testing.T) {
	pool := newSessionPool(4, time.Minute)
	s := pool.acquire("reset-bind", false, false)
	s.mu.Lock()
	prevVM := s.vm
	s.hostAPIsBound = true
	s.boundReadOnly = false
	s.boundAllowShell = true
	s.dollarFn = s.vm.ToValue(func() {})
	s.boundFilesGlobal = true
	s.mu.Unlock()

	s2 := pool.acquire("reset-bind", false, true)
	if s2 != s {
		t.Fatalf("expected reset to reuse session slot")
	}
	s2.mu.Lock()
	defer s2.mu.Unlock()
	if s2.vm == nil || s2.vm == prevVM {
		t.Fatalf("expected fresh VM after reset")
	}
	if s2.hostAPIsBound || s2.boundReadOnly || s2.boundAllowShell || s2.dollarFn != nil || s2.boundFilesGlobal {
		t.Fatalf("expected all binding flags and dollarFn to be cleared after reset, got hostAPIsBound=%v boundReadOnly=%v boundAllowShell=%v dollarFn=%v boundFilesGlobal=%v",
			s2.hostAPIsBound, s2.boundReadOnly, s2.boundAllowShell, s2.dollarFn, s2.boundFilesGlobal)
	}
}

func stringSharesBacking(sub, parent string) bool {
	if len(sub) == 0 || len(parent) == 0 {
		return false
	}
	subPtr := uintptr(unsafe.Pointer(unsafe.StringData(sub)))
	parentStart := uintptr(unsafe.Pointer(unsafe.StringData(parent)))
	parentEnd := parentStart + uintptr(len(parent))
	return subPtr >= parentStart && subPtr < parentEnd
}

func TestScratchConsolePerLineAndUTF8Trim(t *testing.T) {
	sc := newScratchConsoleWithLimits(5, 10, 10)

	// 8 ASCII bytes + 4-byte emoji + trailing bytes -> must trim cleanly at 8 bytes.
	payload := "abcdefgh😀trailing"
	sc.Write(payload)

	got := sc.Buffer()
	if got != "abcdefgh" {
		t.Fatalf("Buffer() = %q, want %q", got, "abcdefgh")
	}
	if !utf8.ValidString(got) {
		t.Fatalf("Buffer() is not valid UTF-8")
	}
	if sc.Dropped() != 0 {
		t.Fatalf("Dropped() = %d, want 0", sc.Dropped())
	}
	if sc.totalBytes != len("abcdefgh") || sc.count != 1 {
		t.Fatalf("expected totalBytes=%d count=1, got totalBytes=%d count=%d", len("abcdefgh"), sc.totalBytes, sc.count)
	}
	if stringSharesBacking(sc.lines[0], payload) {
		t.Fatalf("expected trimmed line to be cloned off oversized payload backing array")
	}

	// Single line equal to per-line cap (and total cap) must be retained as 1 line.
	exact := strings.Repeat("k", 10)
	sc.Write(exact)
	if got := sc.Buffer(); got != exact {
		t.Fatalf("Buffer() = %q, want %q", got, exact)
	}
	if sc.count != 1 || sc.totalBytes != 10 || sc.Dropped() != 1 {
		t.Fatalf("unexpected state after exact-cap line: count=%d totalBytes=%d dropped=%d", sc.count, sc.totalBytes, sc.Dropped())
	}
}

func TestScratchConsoleTotalBytesEvictionAndWraparound(t *testing.T) {
	sc := newScratchConsoleWithLimits(5, 16, 25)

	// Push 3 lines of 10 bytes each before reaching maxLines=5.
	// Line 1 (10B) + Line 2 (10B) = 20B <= 25B; Line 3 pushes total to 30B -> evicts Line 1.
	sc.Write("aaaaaaaaaa")
	sc.Write("bbbbbbbbbb")
	sc.Write("cccccccccc")

	if got := sc.Buffer(); got != "bbbbbbbbbb\ncccccccccc" {
		t.Fatalf("Buffer() = %q, want %q", got, "bbbbbbbbbb\ncccccccccc")
	}
	if sc.Dropped() != 1 || sc.count != 2 || sc.totalBytes != 20 {
		t.Fatalf("unexpected state: dropped=%d count=%d totalBytes=%d", sc.Dropped(), sc.count, sc.totalBytes)
	}
	if sc.lines[0] != "" {
		t.Fatalf("expected evicted slot 0 to be cleared to empty string, got %q", sc.lines[0])
	}

	// Push more lines so len(sc.lines) hits maxLines=5 and wraps around.
	sc.Write("dddddddddd") // evicts b
	sc.Write("eeeeeeeeee") // evicts c (len(lines) == 5)
	sc.Write("ffffffffff") // wraps to index 0, evicts d
	sc.Write("gggggggggg") // wraps to index 1, evicts e

	want := "ffffffffff\ngggggggggg"
	if got := sc.Buffer(); got != want {
		t.Fatalf("Buffer() after wraparound = %q, want %q", got, want)
	}
	if got := sc.Tail(1); got != "gggggggggg" {
		t.Fatalf("Tail(1) = %q, want %q", got, "gggggggggg")
	}
	if got := sc.Tail(2); got != want {
		t.Fatalf("Tail(2) = %q, want %q", got, want)
	}
	if sc.Dropped() != 5 || sc.count != 2 || sc.totalBytes != 20 {
		t.Fatalf("unexpected wrapped state: dropped=%d count=%d totalBytes=%d", sc.Dropped(), sc.count, sc.totalBytes)
	}
	// Verify all inactive ring slots are cleared to "".
	active := make(map[int]bool, sc.count)
	for i := range sc.count {
		active[(sc.head+i)%len(sc.lines)] = true
	}
	for i, slot := range sc.lines {
		if !active[i] && slot != "" {
			t.Fatalf("inactive slot %d not cleared: %q", i, slot)
		}
	}

	// A single 16B line evicts both 10B lines? 10+16=26 > 25, so f is evicted (10+16=26>25 -> g also evicted!).
	// Wait: f(10)+g(10)+h(16)=36 -> evict f -> g(10)+h(16)=26 > 25 -> evict g -> h(16) <= 25.
	sc.Write(strings.Repeat("h", 16))
	if got := sc.Buffer(); got != strings.Repeat("h", 16) {
		t.Fatalf("Buffer() after multi-evict = %q, want %q", got, strings.Repeat("h", 16))
	}
	if sc.Dropped() != 7 || sc.count != 1 || sc.totalBytes != 16 {
		t.Fatalf("unexpected state after multi-evict: dropped=%d count=%d totalBytes=%d", sc.Dropped(), sc.count, sc.totalBytes)
	}
}

func TestScratchConsoleBulkWriteByteCapAndDetachedSubstrings(t *testing.T) {
	sc := newScratchConsoleWithLimits(4, 12, 20)
	sc.Write("old-1")
	sc.Write("old-2")

	// 6 lines (>= maxLines=4). Last 4 are:
	//   "line3-aaaa" (10B)
	//   "line4-bbbb" (10B)
	//   "line5-ccc😀xx" (9B + 4B emoji = 13B > 12B -> trimmed to 9B: "line5-ccc")
	//   "line6-dddd" (10B)
	// From end: "line6-dddd" (10B) + "line5-ccc" (9B) = 19B <= 20B; adding "line4-bbbb" (10B) = 29B > 20B -> stop!
	payload := strings.Join([]string{
		"line1-drop",
		"line2-drop",
		"line3-aaaa",
		"line4-bbbb",
		"line5-ccc😀xx",
		"line6-dddd",
	}, "\n")
	sc.Write(payload)

	want := "line5-ccc\nline6-dddd"
	if got := sc.Buffer(); got != want {
		t.Fatalf("Buffer() = %q, want %q", got, want)
	}
	// prevCount (2) + lineCount (6) - keptCount (2) = 6 dropped.
	if sc.Dropped() != 6 || sc.count != 2 || sc.totalBytes != 19 {
		t.Fatalf("unexpected bulk state: dropped=%d count=%d totalBytes=%d", sc.Dropped(), sc.count, sc.totalBytes)
	}
	for i := range sc.count {
		line := sc.lines[(sc.head+i)%len(sc.lines)]
		if !utf8.ValidString(line) {
			t.Fatalf("line %d is not valid UTF-8: %q", i, line)
		}
		if stringSharesBacking(line, payload) {
			t.Fatalf("bulk Write retained line %d shares backing array with input payload", i)
		}
	}

	// Non-bulk multi-line Write (lineCount < maxLines) must also detach substrings from input.
	sc2 := newScratchConsoleWithLimits(5, 16, 64)
	multi := "alpha\nbeta\ngamma"
	sc2.Write(multi)
	if got := sc2.Buffer(); got != multi {
		t.Fatalf("Buffer() = %q, want %q", got, multi)
	}
	for i := range sc2.count {
		if stringSharesBacking(sc2.lines[i], multi) {
			t.Fatalf("non-bulk multi-line Write retained line %d shares backing array with input", i)
		}
	}
}

func TestScratchConsoleClearResetsByteTracking(t *testing.T) {
	sc := newScratchConsoleWithLimits(5, 16, 20)
	sc.Write("aaaaaaaaaa")
	sc.Write("bbbbbbbbbb")
	sc.Write("cccccccccc") // triggers byte-cap eviction

	if sc.totalBytes == 0 || sc.count == 0 || sc.dropped == 0 {
		t.Fatalf("expected non-zero tracking before Clear: totalBytes=%d count=%d dropped=%d", sc.totalBytes, sc.count, sc.dropped)
	}

	sc.Clear()
	if sc.count != 0 || sc.totalBytes != 0 || sc.head != 0 || sc.dropped != 0 {
		t.Fatalf("expected Clear to reset counters, got count=%d totalBytes=%d head=%d dropped=%d",
			sc.count, sc.totalBytes, sc.head, sc.dropped)
	}
	if got := sc.Buffer(); got != "" {
		t.Fatalf("Buffer() after Clear = %q, want empty", got)
	}
	// Reuse after Clear should track bytes accurately from 0.
	sc.Write("1234567890")
	sc.Write("abcdefghij")
	if sc.count != 2 || sc.totalBytes != 20 || sc.Dropped() != 0 {
		t.Fatalf("unexpected state after post-Clear reuse: count=%d totalBytes=%d dropped=%d", sc.count, sc.totalBytes, sc.Dropped())
	}
	if got := sc.Buffer(); got != "1234567890\nabcdefghij" {
		t.Fatalf("Buffer() after post-Clear reuse = %q", got)
	}
}

func makeMultiLinePayload(n int) string {
	var b strings.Builder
	b.Grow(n * 24)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "log entry number %06d", i)
	}
	return b.String()
}

func BenchmarkScratchConsoleWrite(b *testing.B) {
	for _, n := range []int{10_000, 50_000, 100_000} {
		payload := makeMultiLinePayload(n)
		b.Run(fmt.Sprintf("multiline_%d", n), func(b *testing.B) {
			sc := newScratchConsole(defaultScratchMaxLines)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				sc.Write(payload)
			}
		})
	}

	b.Run("singleline_50000", func(b *testing.B) {
		sc := newScratchConsole(defaultScratchMaxLines)
		line := "log entry single line payload"
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			for j := 0; j < 50_000; j++ {
				sc.Write(line)
			}
		}
	})
}
