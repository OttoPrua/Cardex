package sched

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/proc"
)

func nativeRPCBinary(ctx context.Context, name string) (string, []string, string) {
	env := proc.CompatibleChildEnv(ctx, os.Environ())
	binary, err := proc.LookPath(name, env)
	if errors.Is(err, exec.ErrNotFound) {
		return "", nil, "collector_missing"
	}
	if err != nil {
		return "", nil, "collector_failed"
	}
	return binary, env, ""
}

func nativeCollectorCommand(ctx context.Context, binary string, args, env []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = env
	proc.NewGroup(cmd)
	cmd.Cancel = sync.OnceValue(func() error {
		pid := cmd.Process.Pid
		if err := host.SignalGroup(pid, syscall.SIGKILL); err != nil {
			return host.SignalProcess(pid, syscall.SIGKILL)
		}
		return nil
	})
	return cmd
}

func readNativeRPC(ctx context.Context, binary string, args, env []string, timeout time.Duration, initialize, request string) (json.RawMessage, string) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := nativeCollectorCommand(ctx, binary, args, env)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, "collector_failed"
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "collector_failed"
	}
	defer stdout.Close()
	if err := cmd.Start(); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "collector_missing"
		}
		return nil, "collector_failed"
	}
	defer func() {
		_ = cmd.Cancel()
		_ = cmd.Wait()
	}()
	stop := context.AfterFunc(ctx, func() { _ = stdout.Close() })
	defer stop()

	output := &io.LimitedReader{R: stdout, N: collectorMaxOutput + 1}
	lines := bufio.NewScanner(output)
	lines.Buffer(make([]byte, 4096), collectorMaxOutput)
	rpcStatus := func(status string) string {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "collector_timeout"
		}
		return status
	}
	if _, err := io.WriteString(stdin, initialize); err != nil {
		return nil, rpcStatus("collector_failed")
	}
	if _, status := readNativeRPCReply(lines, output, 1); status != "" {
		return nil, rpcStatus(status)
	}
	if _, err := io.WriteString(stdin, request); err != nil {
		return nil, rpcStatus("collector_failed")
	}
	raw, status := readNativeRPCReply(lines, output, 2)
	return raw, rpcStatus(status)
}

func readNativeRPCReply(lines *bufio.Scanner, output *io.LimitedReader, id int) (json.RawMessage, string) {
	for lines.Scan() {
		var reply struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if output.N == 0 || json.Unmarshal(lines.Bytes(), &reply) != nil {
			break
		}
		if reply.ID == nil && reply.Method != "" && reply.Result == nil && reply.Error == nil {
			continue
		}
		if reply.ID == nil || *reply.ID != id || reply.Method != "" {
			break
		}
		if e := reply.Error; e != nil && reply.Result == nil {
			msg := strings.ToLower(e.Message)
			if e.Code == 401 || strings.Contains(msg, "authentication required") ||
				strings.Contains(msg, "not authenticated") || strings.Contains(msg, "not logged in") || strings.Contains(msg, "grok login") {
				return nil, "collector_unauthorized"
			}
			return nil, "collector_failed"
		}
		if reply.Error == nil && len(reply.Result) > 0 && reply.Result[0] == '{' {
			return reply.Result, ""
		}
		break
	}
	return nil, "invalid_snapshot"
}
