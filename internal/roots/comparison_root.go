package roots

import (
	"os"
	"path/filepath"
	"strings"
)

// ComparisonWorktreeRoot accepts only trailing separator equivalence on an
// absolute configured path. Lexically unsafe aliases are not made eligible.
func ComparisonWorktreeRoot(configured, home string) string {
	if strings.TrimSpace(configured) == "" {
		return filepath.Join(home, "worktrees")
	}
	if !filepath.IsAbs(configured) {
		return configured
	}
	clean := filepath.Clean(configured)
	if filepath.Dir(clean) == clean || len(clean) >= len(configured) || !strings.HasPrefix(configured, clean) {
		return configured
	}
	for i := len(clean); i < len(configured); i++ {
		if !os.IsPathSeparator(configured[i]) {
			return configured
		}
	}
	return clean
}
