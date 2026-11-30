//go:build windows

package runner

import "os"

func openBudgetFakeFixture(path string) (*os.File, error) {
	return os.Open(path)
}
