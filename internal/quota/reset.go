package quota

import (
	"regexp"
	"strings"
	"time"
	"unicode"
)

var resetAssoc = regexp.MustCompile(`(?i)\bresets?(?:[ \t_.:='"\-]{0,12}(?:at|time|timestamp))?[ \t_.:='"\-]{0,12}(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2}))`)
var relativeResetAssoc = regexp.MustCompile(`(?i)\b(?:resets?|try[ \t]+again)[ \t_.:='"\-]{0,12}in[ \t_.:='"\-]{0,12}((?:\d+(?:\.\d+)?(?:ns|us|µs|μs|ms|s|m|h))(?:[ \t]*\d+(?:\.\d+)?(?:ns|us|µs|μs|ms|s|m|h))*)(?:$|[^a-zA-Z0-9])`)

// FindReset returns an absolute timestamp that is written as a reset. An event
// time in the same text is not a reset.
func FindReset(text string) (time.Time, bool) {
	return FindResetAt(text, time.Time{})
}

// FindResetAt also resolves relative reset durations from the attempt end.
// Without an anchor, relative text deliberately has no wall-clock meaning.
func FindResetAt(text string, anchor time.Time) (time.Time, bool) {
	if m := resetAssoc.FindStringSubmatch(text); m != nil {
		if t, err := time.Parse(time.RFC3339Nano, m[1]); err == nil {
			return t, true
		}
		if t, err := time.Parse(time.RFC3339, m[1]); err == nil {
			return t, true
		}
	}
	if anchor.IsZero() {
		return time.Time{}, false
	}
	m := relativeResetAssoc.FindStringSubmatch(text)
	if m == nil {
		return time.Time{}, false
	}
	duration := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, m[1])
	d, err := time.ParseDuration(strings.ToLower(duration))
	if err != nil || d < 0 {
		return time.Time{}, false
	}
	return anchor.Add(d), true
}
