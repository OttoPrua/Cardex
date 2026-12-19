package model_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestS1AcceptValidateAcceptance(t *testing.T) {
	if err := model.ValidateAcceptance(nil); err != nil {
		t.Fatalf("nil list failed: %v", err)
	}
	if err := model.ValidateAcceptance([]string{}); err != nil {
		t.Fatalf("empty list failed: %v", err)
	}
	valid := []string{
		`go test ./...`,
		`CGO_ENABLED=0 FOO="bar baz" go test -run 'Test中文' ./...`,
		`rg '中文关键字' README.md`,
		`echo "全部通过"`,
		`./scripts/verify.sh --label 中文`,
	}
	if err := model.ValidateAcceptance(valid); err != nil {
		t.Fatalf("valid commands rejected: %v", err)
	}
	invalid := []string{
		`运行所有单元测试并确认通过`,
		`FOO=1 检查登录流程`,
		`go，test ./...`,
		`- 确认接口返回 200`,
		`1、确认页面正常渲染`,
	}
	for _, cmd := range invalid {
		err := model.ValidateAcceptance([]string{"go test ./...", cmd})
		if err == nil {
			t.Errorf("mixed list with %q should fail", cmd)
			continue
		}
		if !strings.Contains(strings.ToLower(err.Error()), "checklist") {
			t.Errorf("error for %q should mention checklist: %v", cmd, err)
		}
	}
}

func TestS1AcceptIsMissingFirstCommand127(t *testing.T) {
	dir := t.TempDir()
	if !model.IsMissingFirstCommand127("nonexistent_cmd_xyz_12345 --flag", dir, 127, []byte("sh: 1: nonexistent_cmd_xyz_12345: not found\n")) {
		t.Fatal("missing first command 127 should return true")
	}
	script := filepath.Join(dir, "fail127.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 127\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if model.IsMissingFirstCommand127("./fail127.sh", dir, 127, []byte("inner_missing: not found\n")) {
		t.Fatal("existing script returning 127 must remain a normal test failure")
	}
	if model.IsMissingFirstCommand127("exit 127", dir, 127, []byte("not found")) {
		t.Fatal("builtin exit 127 must remain a normal test failure")
	}
}
