package sched

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/positioning"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/sandbox"
	"github.com/OttoPrua/Cardex/internal/store"
)

const modelProbePrompt = "No tools. Reply only with the letters immediately after N and J, in that order."

var (
	grokListedModel     = regexp.MustCompile(`^(grok-[a-z0-9][a-z0-9.-]*)(?:[ \t]+\((?:current|default)\))?$`)
	opencodeListedModel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*/[a-zA-Z0-9][a-zA-Z0-9._:/-]*$`)
	rejectedProbeModel  = regexp.MustCompile(`(?i)\b(?:unknown model(?: id)?|invalid model(?: id)?|model not found|model does not exist|not a valid model)\b`)
)

func runModelCheck(ctx context.Context, home string, db *store.Store, channels []model.Channel, now time.Time) ([]JobResult, error) {
	rows, err := positioning.Inspect(home, db).Current(ctx)
	if err != nil {
		return nil, err
	}
	ranked := make(map[string]bool)
	for _, row := range rows {
		if len(row.Tiers) != 0 {
			ranked[row.Model] = true
		}
	}
	probed := make(map[string]bool)
	results := []JobResult{}
	for _, ch := range channels {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		adapter, ok := runner.Lookup(string(ch.Runner))
		status := "listing_unsupported"
		var available []string
		if ch.EngineProfile != "" {
			status = "binding_probe_unsupported"
		} else if ok {
			available, status = listNativeModels(ctx, ch.Runner)
		}
		provider := string(ch.Runner)
		results = append(results, JobResult{Provider: provider, Channel: ch.ID, Status: status, At: now})
		for _, name := range available {
			if !ranked[name] {
				results = append(results, JobResult{Provider: provider, Channel: ch.ID, Model: name, Status: "available_unranked", At: now})
			}
		}
		for _, name := range ch.Models {
			if !ranked[name] || ctx.Err() != nil {
				continue
			}
			probed[name] = true
			state := "probe_unsupported"
			if ok && ch.EngineProfile == "" && ch.Runner != model.RunnerFake && !adapter.NeedsPTY() {
				state = probeNativeModel(ctx, adapter, name)
			}
			results = append(results, JobResult{Provider: provider, Channel: ch.ID, Model: name, Status: state, At: now})
		}
	}
	var unassigned []string
	for name := range ranked {
		if !probed[name] {
			unassigned = append(unassigned, name)
		}
	}
	slices.Sort(unassigned)
	for _, name := range unassigned {
		results = append(results, JobResult{Model: name, Status: "no_registered_channel", At: now})
	}
	return results, nil
}

func listNativeModels(ctx context.Context, name model.RunnerName) ([]string, string) {
	var match *regexp.Regexp
	switch name {
	case model.RunnerGrok:
		match = grokListedModel
	case model.RunnerOpenCode:
		match = opencodeListedModel
	default:
		return nil, "listing_unsupported"
	}
	call, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(call, string(name), "models")
	cmd.Env = proc.CompatibleChildEnv(call, os.Environ())
	out, err := boundedOutput(cmd)
	if err != nil {
		return nil, "listing_failed"
	}
	var models []string
	for _, line := range strings.Split(string(out), "\n") {
		parts := match.FindStringSubmatch(strings.TrimSpace(line))
		if len(parts) == 2 {
			models = append(models, parts[1])
		} else if len(parts) == 1 {
			models = append(models, parts[0])
		}
	}
	if len(models) == 0 {
		return nil, "listing_unrecognized"
	}
	slices.Sort(models)
	return slices.Compact(models), "listed"
}

func probeNativeModel(ctx context.Context, adapter runner.Runner, name string) string {
	if runtime.GOOS != "darwin" {
		return "probe_sandbox_unavailable"
	}
	dir, err := os.MkdirTemp("", "cardex-model-check-*")
	if err != nil {
		return "probe_setup_failed"
	}
	defer os.RemoveAll(dir)
	prompt := filepath.Join(dir, "prompt.txt")
	if os.WriteFile(prompt, []byte(modelProbePrompt+"\n"), 0600) != nil {
		return "probe_setup_failed"
	}
	argv, env, err := adapter.Build(runner.LaunchSpec{Model: name, WorkDir: dir, PromptPath: prompt})
	if err != nil || len(argv) == 0 {
		return "probe_setup_failed"
	}
	call, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(call, argv[0], argv[1:]...)
	if cmd.Err != nil {
		return "probe_runner_missing"
	}
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(modelProbePrompt + "\n")
	cmd.Env = proc.CompatibleChildEnv(call, append(os.Environ(), env...))
	wrapped, err := sandbox.WrapScoped(cmd, sandbox.Scope{
		FixedRoots:  []string{dir},
		RunnerRoots: adapter.WritablePaths(),
	})
	if err != nil {
		return "probe_sandbox_unavailable"
	}
	cmd.Path, cmd.Args = wrapped.Path, wrapped.Args
	out := new(limitedOutput)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = time.Second
	err = cmd.Run()
	if call.Err() != nil {
		return "probe_timeout"
	}
	if rejectedProbeModel.Match(out.Bytes()) {
		return "model_not_found"
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) || err != nil || strings.TrimSpace(string(out.Bytes())) == "" {
		return "model_unavailable"
	}
	if cls := adapter.Classify(0, out.Bytes()); cls != "" && cls != model.ErrorPassed {
		return "model_unavailable"
	}
	if bytes.Equal(bytes.TrimSpace(out.Bytes()), []byte("OK")) || bytes.Contains(out.Bytes(), []byte(`"OK"`)) {
		return "probe_passed"
	}
	return "probe_unconfirmed"
}
