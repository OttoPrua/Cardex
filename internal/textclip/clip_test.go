package textclip

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateHeadAndTailLeaveShortStrings(t *testing.T) {
	cases := []string{"", "ascii", "中文", "😀"}
	for _, s := range cases {
		if got := TruncateHead(s, 64); got != s {
			t.Fatalf("head %q -> %q", s, got)
		}
		if got := TruncateTail(s, 64); got != s {
			t.Fatalf("tail %q -> %q", s, got)
		}
		if got := TruncateHead(s, len(s)); got != s {
			t.Fatalf("head exact %q -> %q", s, got)
		}
		if got := TruncateTail(s, len(s)); got != s {
			t.Fatalf("tail exact %q -> %q", s, got)
		}
	}
}

func TestTruncateNonPositiveLimit(t *testing.T) {
	if got := TruncateHead("中文", 0); got != "" {
		t.Fatalf("head zero %q", got)
	}
	if got := TruncateTail("中文", -1); got != "" {
		t.Fatalf("tail negative %q", got)
	}
}

func TestTruncateHeadASCII(t *testing.T) {
	s := strings.Repeat("a", 20)
	got := TruncateHead(s, 7)
	if got != "aaaaaaa" || len(got) != 7 {
		t.Fatalf("got %q", got)
	}
}

func TestTruncateTailASCII(t *testing.T) {
	s := "prefix-" + strings.Repeat("b", 20)
	got := TruncateTail(s, 7)
	if got != "bbbbbbb" || len(got) != 7 {
		t.Fatalf("got %q", got)
	}
}

func TestTruncateHeadDoesNotSplitCJK(t *testing.T) {
	// "中" is 3 bytes. A 400-byte cut of repeated CJK lands mid-rune.
	s := strings.Repeat("中", 200)
	if utf8.ValidString(s[:400]) {
		t.Fatal("fixture cut is already valid; choose a different bound")
	}
	got := TruncateHead(s, 400)
	assertHead(t, s, got, 400)
	if strings.ContainsRune(got, utf8.RuneError) {
		t.Fatalf("replacement rune in %q", got)
	}
}

func TestTruncateTailDoesNotSplitCJK(t *testing.T) {
	s := strings.Repeat("中", 800)
	naive := s[len(s)-2000:]
	if utf8.ValidString(naive) {
		t.Fatal("fixture tail cut is already valid; choose a different bound")
	}
	got := TruncateTail(s, 2000)
	assertTail(t, s, got, 2000)
}

func TestTruncateHeadDoesNotSplitEmoji(t *testing.T) {
	// Leading ASCII shifts a 4-byte emoji off a 200-byte boundary.
	s := "x" + strings.Repeat("😀", 80)
	if utf8.ValidString(s[:200]) {
		t.Fatal("fixture cut is already valid; choose a different bound")
	}
	got := TruncateHead(s, 200)
	assertHead(t, s, got, 200)
	if !strings.HasPrefix(got, "x") {
		t.Fatalf("lost prefix %q", got)
	}
}

func TestTruncateTailDoesNotSplitEmoji(t *testing.T) {
	s := strings.Repeat("😀", 80) + "y"
	naive := s[len(s)-200:]
	if utf8.ValidString(naive) {
		t.Fatal("fixture tail cut is already valid; choose a different bound")
	}
	got := TruncateTail(s, 200)
	assertTail(t, s, got, 200)
	if !strings.HasSuffix(got, "y") {
		t.Fatalf("lost suffix %q", got)
	}
}

func TestTruncateWhenLimitSmallerThanOneRune(t *testing.T) {
	if got := TruncateHead("中文", 2); got != "" {
		t.Fatalf("head %q", got)
	}
	if got := TruncateTail("中文", 2); got != "" {
		t.Fatalf("tail %q", got)
	}
	if got := TruncateHead("中文", 3); got != "中" {
		t.Fatalf("head one rune %q", got)
	}
	if got := TruncateTail("中文", 3); got != "文" {
		t.Fatalf("tail one rune %q", got)
	}
}

func TestTruncateMixedBoundaryLengths(t *testing.T) {
	s := "start-" + strings.Repeat("汉字😀", 40) + "-end"
	for _, max := range []int{1, 2, 3, 4, 5, 7, 8, 11, 50, 199, 200, 201, 399, 400, 401} {
		head := TruncateHead(s, max)
		tail := TruncateTail(s, max)
		assertHead(t, s, head, max)
		assertTail(t, s, tail, max)
	}
}

func assertHead(t *testing.T, original, got string, max int) {
	t.Helper()
	if !utf8.ValidString(got) {
		t.Fatalf("invalid utf-8 head %q from max %d", got, max)
	}
	if len(got) > max {
		t.Fatalf("head len %d > %d", len(got), max)
	}
	if !strings.HasPrefix(original, got) {
		t.Fatalf("head %q is not a prefix of original", got)
	}
}

func assertTail(t *testing.T, original, got string, max int) {
	t.Helper()
	if !utf8.ValidString(got) {
		t.Fatalf("invalid utf-8 tail %q from max %d", got, max)
	}
	if len(got) > max {
		t.Fatalf("tail len %d > %d", len(got), max)
	}
	if !strings.HasSuffix(original, got) {
		t.Fatalf("tail %q is not a suffix of original", got)
	}
}
