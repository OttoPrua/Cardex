//go:build !linux && !darwin && !windows

package workspace

import "os"

func manualFileID(*os.File) (string, bool) { return "", false }
