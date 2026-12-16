package quota

import (
	"regexp"
	"time"
)

var resetAssoc = regexp.MustCompile(`(?i)\bresets?(?:[ \t_.:='"\-]{0,12}(?:at|time|timestamp))?[ \t_.:='"\-]{0,12}(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2}))`)

// FindReset returns a timestamp that is written as a reset. An event time in
// the same text is not a reset.
func FindReset(text string) (time.Time, bool) {
	m := resetAssoc.FindStringSubmatch(text)
	if m == nil {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, m[1]); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, m[1]); err == nil {
		return t, true
	}
	return time.Time{}, false
}
