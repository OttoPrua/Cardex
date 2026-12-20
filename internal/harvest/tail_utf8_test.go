package harvest

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestTailKeepsValidUTF8AtCJKBoundary(t *testing.T) {
	s := strings.Repeat("中", 800) + "TAIL"
	if len(s) <= 2000 {
		t.Fatalf("fixture too short: %d", len(s))
	}
	naive := s[len(s)-2000:]
	if utf8.ValidString(naive) {
		t.Fatal("fixture naive tail is already valid UTF-8")
	}

	got := tail(s)
	if !utf8.ValidString(got) {
		t.Fatalf("tail produced invalid UTF-8: %q", got)
	}
	if len(got) > 2000 {
		t.Fatalf("tail len %d", len(got))
	}
	if !strings.HasSuffix(s, got) {
		t.Fatalf("tail %q is not a suffix", got)
	}
	if !strings.HasSuffix(got, "TAIL") {
		t.Fatalf("lost suffix marker: %q", got)
	}
}

func TestTailKeepsValidUTF8AtEmojiBoundary(t *testing.T) {
	s := "HEAD-" + strings.Repeat("😀", 600) + "-TAIL"
	if len(s) <= 2000 {
		t.Fatalf("fixture too short: %d", len(s))
	}
	naive := s[len(s)-2000:]
	if utf8.ValidString(naive) {
		t.Fatal("fixture naive tail is already valid UTF-8")
	}

	got := tail(s)
	if !utf8.ValidString(got) {
		t.Fatalf("tail produced invalid UTF-8: %q", got)
	}
	if len(got) > 2000 {
		t.Fatalf("tail len %d", len(got))
	}
	if !strings.HasSuffix(got, "-TAIL") {
		t.Fatalf("lost suffix marker: %q", got)
	}
}

func TestTailLeavesShortAndEmptyStrings(t *testing.T) {
	if got := tail(""); got != "" {
		t.Fatalf("empty %q", got)
	}
	if got := tail("  短摘录  "); got != "短摘录" {
		t.Fatalf("short %q", got)
	}
	exact := strings.Repeat("a", 2000)
	if got := tail(exact); got != exact {
		t.Fatalf("exact ascii changed")
	}
}

func TestExcerptForKeepsValidUTF8Tail(t *testing.T) {
	output := []byte(strings.Repeat("汉", 900) + "UNIQUE-TAIL-MARKER")
	got := excerptFor(model.OutcomeNoOutput, acceptOK, "", output)
	if !utf8.ValidString(got) {
		t.Fatalf("excerpt invalid UTF-8: %q", got)
	}
	if len(got) > 2000 {
		t.Fatalf("excerpt len %d", len(got))
	}
	if !strings.HasSuffix(got, "UNIQUE-TAIL-MARKER") {
		t.Fatalf("excerpt %q", got)
	}
}
