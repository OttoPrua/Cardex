package runner

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestKimiStartFailureKeepsValidUTF8AtCJKBoundary(t *testing.T) {
	reason := strings.Repeat("中", 80)
	text := "Failed to start a session: " + reason
	msg, ok := kimiStartFailure(text)
	if !ok {
		t.Fatal("start failure not detected")
	}
	if len(text) <= 200 {
		t.Fatalf("fixture too short: %d", len(text))
	}
	if utf8.ValidString(text[:200]) {
		t.Fatal("fixture naive head is already valid UTF-8")
	}
	if !utf8.ValidString(msg) {
		t.Fatalf("kimiStartFailure produced invalid UTF-8: %q", msg)
	}
	if len(msg) > 200 {
		t.Fatalf("message len %d", len(msg))
	}
	if !strings.HasPrefix(text, msg) {
		t.Fatalf("message %q is not a prefix", msg)
	}
	if !strings.HasPrefix(msg, "Failed to start a session:") {
		t.Fatalf("lost prefix: %q", msg)
	}
}

func TestKimiStartFailureKeepsValidUTF8AtEmojiBoundary(t *testing.T) {
	text := "Failed to start a session: xy" + strings.Repeat("😀", 60)
	if len(text) <= 200 {
		t.Fatalf("fixture too short: %d", len(text))
	}
	if utf8.ValidString(text[:200]) {
		t.Fatal("fixture naive head is already valid UTF-8")
	}

	msg, ok := kimiStartFailure(text)
	if !ok {
		t.Fatal("start failure not detected")
	}
	if !utf8.ValidString(msg) {
		t.Fatalf("kimiStartFailure produced invalid UTF-8: %q", msg)
	}
	if len(msg) > 200 {
		t.Fatalf("message len %d", len(msg))
	}
	if !strings.HasPrefix(text, msg) {
		t.Fatalf("message %q is not a prefix", msg)
	}
}

func TestKimiStartFailureLeavesShortMessages(t *testing.T) {
	text := "Failed to start a session: 未登录"
	msg, ok := kimiStartFailure(text)
	if !ok || msg != text {
		t.Fatalf("short message %q ok=%v", msg, ok)
	}
}
