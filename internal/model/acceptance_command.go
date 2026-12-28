package model

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

// InvalidAcceptanceMarker prefixes excerpts and errors produced when a card's
// acceptance command is descriptive prose or references a missing top-level command.
const InvalidAcceptanceMarker = "invalid acceptance command"

// These markers survive recovery in the attempt's error excerpt.
const (
	BaselineEnvBlockedMarker   = "baseline_env_blocked:"
	AcceptanceAllSkippedMarker = "acceptance_all_skipped:"
)

func IsBaselineEnvBlockedExcerpt(excerpt string) bool {
	return strings.Contains(excerpt, BaselineEnvBlockedMarker)
}

func IsAcceptanceAllSkippedExcerpt(excerpt string) bool {
	return strings.Contains(excerpt, AcceptanceAllSkippedMarker)
}

var (
	envAssignPrefixRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	numberedBulletRe  = regexp.MustCompile(`^\d+[.)、]`)
)

// ValidateAcceptance checks every non-empty acceptance command in commands.
// An empty list is valid. Mixed lists fail as a whole so prose is never
// silently skipped or partially accepted.
func ValidateAcceptance(commands []string) error {
	for i, raw := range commands {
		if err := ValidateAcceptanceCommand(raw); err != nil {
			return fmt.Errorf("acceptance[%d]: %w", i, err)
		}
	}
	return nil
}

// ValidateAcceptanceCommand validates a single acceptance shell command.
// Leading KEY=VAL assignments are skipped; CJK arguments after the first
// command token are allowed. Leading CJK prose, full-width punctuation in the
// first token, or list-bullet prefixes are rejected with a hint to use checklist.
func ValidateAcceptanceCommand(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") || numberedBulletRe.MatchString(trimmed) {
		return fmt.Errorf("%s %q: looks like a descriptive item rather than a shell command; put descriptive checks in checklist", InvalidAcceptanceMarker, trimmed)
	}
	first := FirstAcceptanceToken(trimmed)
	if first == "" {
		return fmt.Errorf("%s %q: missing executable command after assignments; put descriptive checks in checklist", InvalidAcceptanceMarker, trimmed)
	}
	if hasCJKOrFullWidth(first) {
		return fmt.Errorf("%s %q: first token %q contains Chinese text or full-width punctuation; put descriptive checks in checklist", InvalidAcceptanceMarker, trimmed, first)
	}
	return nil
}

// FirstAcceptanceToken returns the first command token after skipping leading
// shell environment variable assignments (e.g. FOO=1 BAR="a b" go test ./...).
func FirstAcceptanceToken(raw string) string {
	token, _ := acceptanceCommand(raw)
	return token
}

// IsGoTestAcceptance recognizes the command without rewriting its cache key.
func IsGoTestAcceptance(raw string) bool {
	token, rest := acceptanceCommand(raw)
	arg, _ := splitShellToken(rest)
	return token == "go" && arg == "test"
}

func acceptanceCommand(raw string) (string, string) {
	s := strings.TrimSpace(raw)
	for s != "" {
		tok, rest := splitShellToken(s)
		if tok == "" {
			break
		}
		if envAssignPrefixRe.MatchString(tok) {
			s = strings.TrimSpace(rest)
			continue
		}
		return tok, rest
	}
	return "", ""
}

func splitShellToken(s string) (string, string) {
	s = strings.TrimLeftFunc(s, unicode.IsSpace)
	if s == "" {
		return "", ""
	}
	var b strings.Builder
	var quote rune
	escaped := false
	i := 0
	for i < len(s) {
		r, size := rune(s[i]), 1
		if r >= 0x80 {
			for _, rr := range s[i:] {
				r = rr
				size = len(string(rr))
				break
			}
		}
		if escaped {
			b.WriteRune(r)
			escaped = false
			i += size
			continue
		}
		if quote != 0 {
			if r == '\\' && quote == '"' {
				escaped = true
				i += size
				continue
			}
			if r == quote {
				quote = 0
				i += size
				continue
			}
			b.WriteRune(r)
			i += size
			continue
		}
		if unicode.IsSpace(r) {
			break
		}
		if r == '\\' {
			escaped = true
			i += size
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			i += size
			continue
		}
		b.WriteRune(r)
		i += size
	}
	return b.String(), s[i:]
}

func hasCJKOrFullWidth(tok string) bool {
	for _, r := range tok {
		if unicode.Is(unicode.Han, r) {
			return true
		}
		// Full-width ASCII variants and CJK symbols/punctuation.
		if (r >= 0x3000 && r <= 0x303F) || (r >= 0xFF01 && r <= 0xFF60) || (r >= 0xFFE0 && r <= 0xFFEF) {
			return true
		}
		switch r {
		case '“', '”', '‘', '’', '—', '…':
			return true
		}
	}
	return false
}

// IsInvalidAcceptanceExcerpt reports whether an acceptance failure excerpt was
// produced by an invalid or missing-command acceptance entry.
func IsInvalidAcceptanceExcerpt(excerpt string) bool {
	return strings.Contains(strings.ToLower(excerpt), InvalidAcceptanceMarker)
}

var shellBuiltins = map[string]bool{
	"cd": true, "echo": true, "eval": true, "exec": true, "exit": true,
	"export": true, "false": true, "printf": true, "pwd": true, "read": true,
	"set": true, "shift": true, "source": true, "test": true, "true": true,
	"umask": true, "unset": true, "[": true, "[[": true, ".": true, ":": true,
	"if": true, "for": true, "while": true, "until": true, "case": true, "{": true, "(": true,
}

// IsMissingFirstCommand127 reports whether an exit-127 failure was caused by
// the command's own first token not existing (rather than a script itself
// running and exiting 127 internally).
func IsMissingFirstCommand127(command, dir string, exit int, output []byte) bool {
	if exit != 127 {
		return false
	}
	first := FirstAcceptanceToken(command)
	if first == "" || shellBuiltins[first] {
		return false
	}
	// If the first token is a path that exists on disk, the script itself ran and returned 127.
	if strings.ContainsRune(first, '/') || strings.ContainsRune(first, os.PathSeparator) {
		cand := first
		if !filepath.IsAbs(cand) && dir != "" {
			cand = filepath.Join(dir, cand)
		}
		if _, err := os.Stat(cand); err == nil {
			return false
		}
	} else if _, err := exec.LookPath(first); err == nil {
		return false
	}
	low := strings.ToLower(string(output))
	firstLow := strings.ToLower(first)
	if !strings.Contains(low, "not found") && !strings.Contains(low, "no such file") {
		return false
	}
	return strings.Contains(low, firstLow)
}
