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

func stringAliasesParent(child, parent string) bool {
	if len(child) == 0 || len(parent) == 0 {
		return false
	}
	cPtr := uintptr(unsafe.Pointer(unsafe.StringData(child)))
	pStart := uintptr(unsafe.Pointer(unsafe.StringData(parent)))
	pEnd := pStart + uintptr(len(parent))
	return cPtr >= pStart && cPtr < pEnd
}

func TestScratchConsolePerLineAndTotalByteCaps(t *testing.T) {
	sc := newScratchConsoleWithLimits(50, 16, 40)

	// Oversized single line is trimmed to maxLineBytes and detached from input backing array.
	bigA := strings.Repeat("a", 128)
	sc.Write(bigA)
	wantA := strings.Repeat("a", 16)
	if got := sc.Buffer(); got != wantA {
		t.Fatalf("Buffer() = %q, want %q", got, wantA)
	}
	if sc.totalBytes != 16 || sc.count != 1 || sc.Dropped() != 0 {
		t.Fatalf("unexpected state after bigA: totalBytes=%d count=%d dropped=%d", sc.totalBytes, sc.count, sc.Dropped())
	}
	if stringAliasesParent(sc.lines[0], bigA) {
		t.Fatalf("expected trimmed single line to be detached from oversized backing array")
	}

	// Second 16-byte line fits (32 <= 40).
	wantB := strings.Repeat("b", 16)
	sc.Write(wantB)
	if got := sc.Buffer(); got != wantA+"\n"+wantB {
		t.Fatalf("Buffer() = %q, want %q", got, wantA+"\n"+wantB)
	}
	if sc.totalBytes != 32 || sc.count != 2 || sc.Dropped() != 0 {
		t.Fatalf("unexpected state after wantB: totalBytes=%d count=%d dropped=%d", sc.totalBytes, sc.count, sc.Dropped())
	}

	// Third 16-byte line exceeds 40 -> evicts wantA, clears slot 0, increments dropped.
	wantC := strings.Repeat("c", 16)
	sc.Write(wantC)
	if got := sc.Buffer(); got != wantB+"\n"+wantC {
		t.Fatalf("Buffer() = %q, want %q", got, wantB+"\n"+wantC)
	}
	if sc.totalBytes != 32 || sc.count != 2 || sc.Dropped() != 1 {
		t.Fatalf("unexpected state after wantC: totalBytes=%d count=%d dropped=%d", sc.totalBytes, sc.count, sc.Dropped())
	}
	if sc.lines[0] != "" {
		t.Fatalf("expected evicted slot 0 to be cleared to empty string, got %q", sc.lines[0])
	}
	if got := sc.Tail(1); got != wantC {
		t.Fatalf("Tail(1) = %q, want %q", got, wantC)
	}

	// Keep at least one trimmed line when a single line equals maxLineBytes == maxBytes.
	scOne := newScratchConsoleWithLimits(10, 16, 16)
	scOne.Write("old-line")
	scOne.Write(strings.Repeat("z", 64))
	wantZ := strings.Repeat("z", 16)
	if got := scOne.Buffer(); got != wantZ {
		t.Fatalf("Buffer() = %q, want %q", got, wantZ)
	}
	if scOne.totalBytes != 16 || scOne.count != 1 || scOne.Dropped() != 1 {
		t.Fatalf("unexpected state for single max-cap line: totalBytes=%d count=%d dropped=%d", scOne.totalBytes, scOne.count, scOne.Dropped())
	}

	// Wraparound + byte eviction after reaching maxLines.
	scWrap := newScratchConsoleWithLimits(4, 16, 20)
	for _, s := range []string{"1", "2", "3", "4", "5"} {
		scWrap.Write(s)
	}
	if got := scWrap.Buffer(); got != "2\n3\n4\n5" {
		t.Fatalf("pre-evict Buffer() = %q, want %q", got, "2\n3\n4\n5")
	}
	scWrap.Write(strings.Repeat("x", 16))
	if got := scWrap.Buffer(); got != "3\n4\n5\n"+strings.Repeat("x", 16) {
		t.Fatalf("post-x Buffer() = %q", got)
	}
	if scWrap.totalBytes != 19 || scWrap.count != 4 {
		t.Fatalf("unexpected post-x state: totalBytes=%d count=%d", scWrap.totalBytes, scWrap.count)
	}
	scWrap.Write(strings.Repeat("y", 16))
	if got := scWrap.Buffer(); got != strings.Repeat("y", 16) {
		t.Fatalf("post-y Buffer() = %q, want %q", got, strings.Repeat("y", 16))
	}
	if scWrap.totalBytes != 16 || scWrap.count != 1 {
		t.Fatalf("unexpected post-y state: totalBytes=%d count=%d", scWrap.totalBytes, scWrap.count)
	}
}

func TestScratchConsoleMultiLineBulkByteCapAndDetach(t *testing.T) {
	// Case 1: lineCount < maxLines, total bytes exceed maxBytes -> drops old + older new lines, detaches retained lines.
	sc := newScratchConsoleWithLimits(10, 12, 24)
	sc.Write("seed")
	payload := strings.Join([]string{
		strings.Repeat("1", 20),
		strings.Repeat("2", 20),
		strings.Repeat("3", 20),
		strings.Repeat("4", 20),
	}, "\n")
	sc.Write(payload)

	want := strings.Repeat("3", 12) + "\n" + strings.Repeat("4", 12)
	if got := sc.Buffer(); got != want {
		t.Fatalf("Buffer() = %q, want %q", got, want)
	}
	if sc.totalBytes != 24 || sc.count != 2 || sc.Dropped() != 3 {
		t.Fatalf("unexpected state: totalBytes=%d count=%d dropped=%d", sc.totalBytes, sc.count, sc.Dropped())
	}
	for i := 0; i < sc.count; i++ {
		if stringAliasesParent(sc.lines[i], payload) {
			t.Fatalf("retained line %d aliases original multi-line payload backing array", i)
		}
	}

	// Case 2: lineCount >= maxLines, bulk path trims per-line and respects maxBytes.
	scBulk := newScratchConsoleWithLimits(3, 10, 15)
	scBulk.Write("prev1\nprev2")
	bulkPayload := "aaaaaaaaaaaa\nbbbbbbbbbbbb\ncccccc\ndddddd\neeeeee"
	scBulk.Write(bulkPayload)
	if got := scBulk.Buffer(); got != "dddddd\neeeeee" {
		t.Fatalf("bulk Buffer() = %q, want %q", got, "dddddd\neeeeee")
	}
	if scBulk.totalBytes != 12 || scBulk.count != 2 || scBulk.Dropped() != 5 {
		t.Fatalf("unexpected bulk state: totalBytes=%d count=%d dropped=%d", scBulk.totalBytes, scBulk.count, scBulk.Dropped())
	}
	for i := 0; i < scBulk.count; i++ {
		if stringAliasesParent(scBulk.lines[i], bulkPayload) {
			t.Fatalf("bulk retained line %d aliases original payload backing array", i)
		}
	}

	// Case 3: lineCount < maxLines, len(raw) > maxBytes, but trimmed lines fit with existing lines.
	scKeep := newScratchConsoleWithLimits(10, 5, 20)
	scKeep.Write("old")
	scKeep.Write(strings.Repeat("a", 30) + "\n" + strings.Repeat("b", 30))
	if got := scKeep.Buffer(); got != "old\naaaaa\nbbbbb" {
		t.Fatalf("Buffer() = %q, want %q", got, "old\naaaaa\nbbbbb")
	}
	if scKeep.totalBytes != 13 || scKeep.count != 3 || scKeep.Dropped() != 0 {
		t.Fatalf("unexpected keep state: totalBytes=%d count=%d dropped=%d", scKeep.totalBytes, scKeep.count, scKeep.Dropped())
	}
}

func TestScratchConsoleUTF8BoundaryAndClearReset(t *testing.T) {
	sc := newScratchConsoleWithLimits(10, 10, 20)

	// 9 ASCII bytes + 4-byte emoji ("🚀") straddles the 10-byte per-line cap.
	sc.Write("abcdefghi🚀tail")
	got := sc.Buffer()
	if got != "abcdefghi" {
		t.Fatalf("Buffer() = %q, want %q", got, "abcdefghi")
	}
	if !utf8.ValidString(got) {
		t.Fatalf("expected valid UTF-8 after per-line trim")
	}
	if sc.totalBytes != 9 || sc.count != 1 {
		t.Fatalf("unexpected state: totalBytes=%d count=%d", sc.totalBytes, sc.count)
	}

	// Clear resets totalBytes, count, head, and dropped.
	sc.Write("1234567890")
	sc.Write("zzzzzzzzzz")
	if sc.Dropped() == 0 {
		t.Fatalf("expected dropped > 0 before Clear")
	}
	sc.Clear()
	if sc.totalBytes != 0 || sc.count != 0 || sc.head != 0 || sc.Dropped() != 0 || sc.Buffer() != "" {
		t.Fatalf("expected Clear to reset all counters, got totalBytes=%d count=%d head=%d dropped=%d buf=%q",
			sc.totalBytes, sc.count, sc.head, sc.Dropped(), sc.Buffer())
	}

	// Reuse after Clear enforces byte caps normally.
	sc.Write("1234567890")
	sc.Write("abcdefghij")
	if got := sc.Buffer(); got != "1234567890\nabcdefghij" || sc.totalBytes != 20 || sc.Dropped() != 0 {
		t.Fatalf("unexpected post-Clear reuse state: buf=%q totalBytes=%d dropped=%d", got, sc.totalBytes, sc.Dropped())
	}
	sc.Write("!")
	if got := sc.Buffer(); got != "abcdefghij\n!" || sc.totalBytes != 11 || sc.Dropped() != 1 {
		t.Fatalf("unexpected post-Clear eviction state: buf=%q totalBytes=%d dropped=%d", got, sc.totalBytes, sc.Dropped())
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
