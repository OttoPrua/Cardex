package host

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestExcerptKeepsValidUTF8AtCJKBoundary(t *testing.T) {
	line := "error:" + strings.Repeat("中", 200)
	if len(line) <= 400 {
		t.Fatalf("fixture too short: %d", len(line))
	}
	if utf8.ValidString(line[:400]) {
		t.Fatal("fixture naive head is already valid UTF-8")
	}

	got := excerpt([]byte("ok\n"+line+"\n"), model.ErrorLaunchFailed)
	if !utf8.ValidString(got) {
		t.Fatalf("excerpt produced invalid UTF-8: %q", got)
	}
	if len(got) > 400 {
		t.Fatalf("excerpt len %d", len(got))
	}
	if !strings.HasPrefix(line, got) {
		t.Fatalf("excerpt %q is not a prefix of the picked line", got)
	}
	if !strings.HasPrefix(got, "error:") {
		t.Fatalf("lost error prefix: %q", got)
	}
}

func TestExcerptKeepsValidUTF8AtEmojiBoundary(t *testing.T) {
	line := "denied " + strings.Repeat("😀", 120)
	if len(line) <= 400 {
		t.Fatalf("fixture too short: %d", len(line))
	}
	if utf8.ValidString(line[:400]) {
		t.Fatal("fixture naive head is already valid UTF-8")
	}

	got := excerpt([]byte(line), "")
	if !utf8.ValidString(got) {
		t.Fatalf("excerpt produced invalid UTF-8: %q", got)
	}
	if len(got) > 400 {
		t.Fatalf("excerpt len %d", len(got))
	}
	if !strings.HasPrefix(line, got) {
		t.Fatalf("excerpt %q is not a prefix", got)
	}
}

func TestExcerptLeavesShortLines(t *testing.T) {
	got := excerpt([]byte("error: 权限不足\n"), model.ErrorLaunchFailed)
	if got != "error: 权限不足" {
		t.Fatalf("short excerpt %q", got)
	}
}

func TestTrimExcerptKeepsValidUTF8AtCJKBoundary(t *testing.T) {
	s := "  " + strings.Repeat("文", 200) + "  "
	trimmed := strings.TrimSpace(s)
	if len(trimmed) <= 400 {
		t.Fatalf("fixture too short: %d", len(trimmed))
	}
	if utf8.ValidString(trimmed[:400]) {
		t.Fatal("fixture naive head is already valid UTF-8")
	}

	got := trimExcerpt(s)
	if !utf8.ValidString(got) {
		t.Fatalf("trimExcerpt produced invalid UTF-8: %q", got)
	}
	if len(got) > 400 {
		t.Fatalf("trimExcerpt len %d", len(got))
	}
	if !strings.HasPrefix(trimmed, got) {
		t.Fatalf("trimExcerpt %q is not a prefix", got)
	}
}

func TestTrimExcerptKeepsValidUTF8AtEmojiBoundary(t *testing.T) {
	s := "x" + strings.Repeat("😀", 120)
	if len(s) <= 400 {
		t.Fatalf("fixture too short: %d", len(s))
	}
	if utf8.ValidString(s[:400]) {
		t.Fatal("fixture naive head is already valid UTF-8")
	}

	got := trimExcerpt(s)
	if !utf8.ValidString(got) {
		t.Fatalf("trimExcerpt produced invalid UTF-8: %q", got)
	}
	if len(got) > 400 {
		t.Fatalf("trimExcerpt len %d", len(got))
	}
	if !strings.HasPrefix(s, got) || !strings.HasPrefix(got, "x") {
		t.Fatalf("trimExcerpt %q", got)
	}
}

func TestTrimExcerptLeavesShortAndEmptyStrings(t *testing.T) {
	if got := trimExcerpt(""); got != "" {
		t.Fatalf("empty %q", got)
	}
	if got := trimExcerpt("  失败原因  "); got != "失败原因" {
		t.Fatalf("short %q", got)
	}
	exact := strings.Repeat("a", 400)
	if got := trimExcerpt(exact); got != exact {
		t.Fatalf("exact ascii changed")
	}
}
