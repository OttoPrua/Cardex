package sched

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/quota"
)

const nativeCodexTimeout = 15 * time.Second

func collectCodex(ctx context.Context, maxAge time.Duration) (*quota.Subscription, string) {
	env := proc.CompatibleChildEnv(ctx, os.Environ())
	binary, err := proc.LookPath("codex", env)
	if errors.Is(err, exec.ErrNotFound) {
		return nil, "collector_missing"
	}
	if err != nil {
		return nil, "collector_failed"
	}
	return fetchCodexUsage(ctx, binary, env, nativeCodexTimeout, maxAge)
}

func fetchCodexUsage(ctx context.Context, binary string, env []string, timeout, maxAge time.Duration) (*quota.Subscription, string) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-s", "read-only", "-a", "never", "app-server")
	cmd.Env = env
	proc.NewGroup(cmd)
	cmd.Cancel = sync.OnceValue(func() error {
		pid := cmd.Process.Pid
		if err := host.SignalGroup(pid, syscall.SIGKILL); err != nil {
			return host.SignalProcess(pid, syscall.SIGKILL)
		}
		return nil
	})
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
	if _, err := io.WriteString(stdin, "{\"id\":1,\"method\":\"initialize\",\"params\":{\"clientInfo\":{\"name\":\"cardex\",\"version\":\"1\"}}}\n"); err != nil {
		return nil, rpcStatus("collector_failed")
	}
	if _, status := readCodexReply(lines, output, 1); status != "" {
		return nil, rpcStatus(status)
	}
	if _, err := io.WriteString(stdin, "{\"method\":\"initialized\",\"params\":{}}\n{\"id\":2,\"method\":\"account/rateLimits/read\"}\n"); err != nil {
		return nil, rpcStatus("collector_failed")
	}
	raw, status := readCodexReply(lines, output, 2)
	if status != "" {
		return nil, rpcStatus(status)
	}
	return parseCodexLimits(raw, time.Now().UTC(), maxAge)
}

func readCodexReply(lines *bufio.Scanner, output *io.LimitedReader, id int) (json.RawMessage, string) {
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
				strings.Contains(msg, "not authenticated") || strings.Contains(msg, "not logged in") {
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

type codexRPCWindow struct {
	UsedPercent *float64 `json:"usedPercent"`
	Minutes     int      `json:"windowDurationMins"`
	ResetAt     *int64   `json:"resetsAt"`
}

func decodeCodexWindow(raw json.RawMessage) *codexRPCWindow {
	var w codexRPCWindow
	if json.Unmarshal(raw, &w) != nil || w.UsedPercent == nil || *w.UsedPercent < 0 || *w.UsedPercent > 100 || w.Minutes < 0 {
		return nil
	}
	return &w
}

func parseCodexLimits(raw json.RawMessage, now time.Time, maxAge time.Duration) (*quota.Subscription, string) {
	var result struct {
		RateLimits *struct {
			Primary   json.RawMessage `json:"primary"`
			Secondary json.RawMessage `json:"secondary"`
			Credits   json.RawMessage `json:"credits"`
		} `json:"rateLimits"`
	}
	if json.Unmarshal(raw, &result) != nil || result.RateLimits == nil {
		return nil, "invalid_snapshot"
	}
	limits := result.RateLimits
	primary, secondary := decodeCodexWindow(limits.Primary), decodeCodexWindow(limits.Secondary)
	const week = 7 * 24 * 60
	if (primary != nil && primary.Minutes == week && (secondary == nil || secondary.Minutes != week)) ||
		(primary == nil && secondary != nil && secondary.Minutes != week) {
		primary, secondary = secondary, primary
	}

	normalized := map[string]any{"provider": "codex", "source": "codex-cli"}
	if primary != nil || secondary != nil {
		usage := map[string]any{"updatedAt": now}
		for id, w := range map[string]*codexRPCWindow{"primary": primary, "secondary": secondary} {
			if w == nil {
				continue
			}
			window := map[string]any{"usedPercent": w.UsedPercent, "windowMinutes": w.Minutes}
			if w.ResetAt != nil && *w.ResetAt > 0 && *w.ResetAt < 253402300800 {
				window["resetsAt"] = time.Unix(*w.ResetAt, 0).UTC()
			}
			usage[id] = window
		}
		normalized["usage"] = usage
	}
	var credits struct {
		Balance string `json:"balance"`
	}
	if json.Unmarshal(limits.Credits, &credits) == nil {
		if balance, err := strconv.ParseFloat(credits.Balance, 64); err == nil && balance >= 0 && !math.IsInf(balance, 0) {
			normalized["credits"] = map[string]any{"remaining": balance, "updatedAt": now, "balanceReadSucceeded": true}
		}
	}
	if normalized["usage"] == nil && normalized["credits"] == nil {
		return nil, "invalid_snapshot"
	}
	sanitized, err := json.Marshal([]map[string]any{normalized})
	if err != nil {
		return nil, "invalid_snapshot"
	}
	sub, err := quota.ParseCodexBarWithAge(bytes.NewReader(sanitized), "codex", now, maxAge)
	if err != nil {
		return nil, "invalid_snapshot"
	}
	return &sub, sub.State
}
