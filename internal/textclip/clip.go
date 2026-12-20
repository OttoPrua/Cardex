// Package textclip truncates strings on UTF-8 rune boundaries.
package textclip

import "unicode/utf8"

// TruncateHead keeps a prefix of s that is at most maxBytes bytes long.
// The cut never splits a UTF-8 rune. Empty and short strings are unchanged.
// A non-positive maxBytes yields the empty string.
func TruncateHead(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// TruncateTail keeps a suffix of s that is at most maxBytes bytes long.
// The cut never splits a UTF-8 rune. Empty and short strings are unchanged.
// A non-positive maxBytes yields the empty string.
func TruncateTail(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}
