package sched

import (
	"errors"
	"io"
	"os"
	"strings"
)

const nativeAPIKeyMaxBytes = 4096

func nativeAPIKey(env, path string) (string, string) {
	key := os.Getenv(env)
	if path != "" {
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			return "", "collector_missing"
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() > nativeAPIKeyMaxBytes {
			return "", "collector_failed"
		}
		f, err := os.Open(path)
		if err != nil {
			return "", "collector_failed"
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, nativeAPIKeyMaxBytes+1))
		if err != nil || len(b) > nativeAPIKeyMaxBytes {
			return "", "collector_failed"
		}
		key = string(b)
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return "", "collector_missing"
	}
	if len(key) > nativeAPIKeyMaxBytes || strings.ContainsAny(key, "\r\n") {
		return "", "collector_failed"
	}
	return key, ""
}
