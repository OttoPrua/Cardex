package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestClipBriefTextKeepsValidUTF8AtCJKBoundary(t *testing.T) {
	// briefTextLimit is 240. A leading ASCII byte shifts CJK off that bound.
	raw := "W" + strings.Repeat("等", 120)
	if len(raw) <= briefTextLimit {
		t.Fatalf("fixture too short: %d", len(raw))
	}
	if utf8.ValidString(raw[:briefTextLimit]) {
		t.Fatal("fixture naive head is already valid UTF-8")
	}

	got := clipBriefText(raw)
	if !utf8.ValidString(got) {
		t.Fatalf("clipBriefText produced invalid UTF-8: %q", got)
	}
	if len(got) > briefTextLimit {
		t.Fatalf("clip len %d", len(got))
	}
	if !strings.HasPrefix(raw, got) || !strings.HasPrefix(got, "W") {
		t.Fatalf("clip %q", got)
	}
}

func TestClipBriefTextKeepsValidUTF8AtEmojiBoundary(t *testing.T) {
	raw := "Q" + strings.Repeat("😀", 80)
	if len(raw) <= briefTextLimit {
		t.Fatalf("fixture too short: %d", len(raw))
	}
	if utf8.ValidString(raw[:briefTextLimit]) {
		t.Fatal("fixture naive head is already valid UTF-8")
	}

	got := clipBriefText(raw)
	if !utf8.ValidString(got) {
		t.Fatalf("clipBriefText produced invalid UTF-8: %q", got)
	}
	if len(got) > briefTextLimit {
		t.Fatalf("clip len %d", len(got))
	}
	if !strings.HasPrefix(raw, got) || !strings.HasPrefix(got, "Q") {
		t.Fatalf("clip %q", got)
	}
}

func TestClipBriefTextLeavesShortStrings(t *testing.T) {
	if got := clipBriefText("  等待输入  "); got != "等待输入" {
		t.Fatalf("short %q", got)
	}
}
