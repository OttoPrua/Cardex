package model

import "path"

// MatchModelPattern reports whether name matches an exact model ID or a
// path.Match glob. filepath.Match is intentionally unused so Windows and
// Linux treat separators the same way.
func MatchModelPattern(pattern, name string) bool {
	if pattern == "" || name == "" {
		return false
	}
	if pattern == name {
		return true
	}
	ok, err := path.Match(pattern, name)
	return err == nil && ok
}

// ValidModelPattern reports whether pattern is a non-empty exact ID or a
// syntactically valid path.Match glob.
func ValidModelPattern(pattern string) bool {
	if pattern == "" {
		return false
	}
	_, err := path.Match(pattern, "")
	return err == nil
}

// MatchAnyModelPattern reports whether name matches any exact ID or glob.
func MatchAnyModelPattern(patterns []string, name string) bool {
	for _, pattern := range patterns {
		if MatchModelPattern(pattern, name) {
			return true
		}
	}
	return false
}
