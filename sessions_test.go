package main

import (
	"fmt"
	"strings"
	"sync"
	"testing"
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
