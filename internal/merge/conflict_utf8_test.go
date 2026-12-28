package merge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/OttoPrua/Cardex/internal/textclip"
)

func TestConflictReportTruncatesCJKOnRuneBoundary(t *testing.T) {
	dir := conflictedRepo(t, "huge.txt", strings.Repeat("文", 4000)+"\n", strings.Repeat("中", 4000)+"\n")
	assertConflictHunkTruncation(t, dir, "huge.txt", true)
}

func TestConflictReportTruncatesEmojiOnRuneBoundary(t *testing.T) {
	dir := conflictedRepo(t, "huge.txt", strings.Repeat("😀", 3000)+"\n", strings.Repeat("😁", 3000)+"\n")
	assertConflictHunkTruncation(t, dir, "huge.txt", true)
}

func TestConflictReportLeavesShortCJKHunks(t *testing.T) {
	dir := conflictedRepo(t, "note.txt", "左侧内容\n", "右侧内容\n")
	report, err := conflictReport(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(report) {
		t.Fatalf("short CJK report is invalid UTF-8: %q", report)
	}
	if strings.Contains(report, conflictHunksTruncated) {
		t.Fatalf("short CJK report was truncated:\n%s", report)
	}
	if !strings.Contains(report, "左侧内容") || !strings.Contains(report, "右侧内容") {
		t.Fatalf("short CJK hunks missing:\n%s", report)
	}
}

func TestConflictReportASCIITruncationUnchanged(t *testing.T) {
	dir := conflictedRepo(t, "huge.txt", strings.Repeat("LEFT\n", 4000), strings.Repeat("RIGHT\n", 4000))
	assertConflictHunkTruncation(t, dir, "huge.txt", false)
}

func assertConflictHunkTruncation(t *testing.T, dir, name string, wantNaiveInvalid bool) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	hunks := conflictHunks(string(body))
	if len(hunks) <= maxConflictHunkBytes {
		t.Fatalf("fixture hunks too short: %d", len(hunks))
	}
	naive := hunks[:maxConflictHunkBytes]
	if wantNaiveInvalid && utf8.ValidString(naive) {
		t.Fatal("fixture naive head is already valid UTF-8")
	}

	report, err := conflictReport(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(report) {
		t.Fatalf("conflict report is invalid UTF-8")
	}
	if !strings.Contains(report, conflictHunksTruncated) {
		t.Fatalf("expected truncated hunks, got %d bytes", len(report))
	}

	got := conflictHunkSection(t, report, name)
	want := truncatedConflictHunks(hunks, maxConflictHunkBytes)
	if got != want {
		t.Fatalf("truncated hunks mismatch: got %d bytes, want %d bytes", len(got), len(want))
	}
	if !utf8.ValidString(got) {
		t.Fatalf("truncated hunks are invalid UTF-8")
	}
	clipped := textclip.TruncateHead(hunks, maxConflictHunkBytes)
	if len(clipped) > maxConflictHunkBytes {
		t.Fatalf("clipped hunks len %d exceeds budget %d", len(clipped), maxConflictHunkBytes)
	}
	if len(got) > maxConflictHunkBytes+1 {
		t.Fatalf("truncated hunks len %d exceeds budget %d", len(got), maxConflictHunkBytes)
	}
	if !strings.HasPrefix(hunks, clipped) {
		t.Fatalf("truncated hunks are not a prefix of the original hunks")
	}
}

func truncatedConflictHunks(hunks string, budget int) string {
	if len(hunks) <= budget {
		return hunks
	}
	hunks = textclip.TruncateHead(hunks, budget)
	if !strings.HasSuffix(hunks, "\n") {
		hunks += "\n"
	}
	return hunks
}

func conflictHunkSection(t *testing.T, report, name string) string {
	t.Helper()
	prefix := "file: " + name + "\n"
	i := strings.Index(report, prefix)
	if i < 0 {
		t.Fatalf("file header missing:\n%s", report[:min(len(report), 200)])
	}
	rest := report[i+len(prefix):]
	rest = strings.TrimSuffix(rest, conflictHunksTruncated)
	return rest
}

func conflictedRepo(t *testing.T, name, left, right string) string {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if _, err := gitCmd(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-b", "main")
	// Keep conflict marker widths stable for the byte-boundary fixtures.
	git("config", "core.autocrlf", "false")
	git("-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "base")
	if err := os.WriteFile(filepath.Join(dir, name), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", name)
	git("-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "file")
	git("checkout", "-b", "other")
	if err := os.WriteFile(filepath.Join(dir, name), []byte(right), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", name)
	git("-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "right")
	git("checkout", "main")
	if err := os.WriteFile(filepath.Join(dir, name), []byte(left), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", name)
	git("-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "left")
	if _, err := gitCmd(dir, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "merge", "--no-edit", "other"); err == nil {
		t.Fatal("expected conflict")
	}
	return dir
}
