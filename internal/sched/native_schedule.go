package sched

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/store"
)

const (
	UsageImportJob     = "usage_import"
	ModelCheckJob      = "model_check"
	collectorMaxOutput = 1 << 20
)

type JobResult struct {
	Provider       string    `json:"provider,omitempty"`
	Channel        string    `json:"channel,omitempty"`
	Model          string    `json:"model,omitempty"`
	Status         string    `json:"status"`
	FallbackReason string    `json:"fallback_reason,omitempty"`
	At             time.Time `json:"at"`
}

type NativeReport struct {
	Job     string      `json:"job"`
	At      time.Time   `json:"at"`
	Results []JobResult `json:"results"`
}

func NativeJob(name string) bool { return name == UsageImportJob || name == ModelCheckJob }

func startNativeSchedules(parent context.Context, home string) func() {
	return startNativeSchedulesWithStore(parent, home, nil)
}

func startNativeSchedulesWithStore(parent context.Context, home string, db *store.Store) func() {
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	for _, job := range []string{UsageImportJob, ModelCheckJob} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(10 * time.Second)
			defer ticker.Stop()
			for ctx.Err() == nil {
				cfg := loop.LoadConfig(home)
				if job == UsageImportJob && cfg.ScheduledJobs.UsageImport.Enabled ||
					job == ModelCheckJob && cfg.ScheduledJobs.ModelCheck.Enabled {
					_, _ = runNativeScheduleWithStore(ctx, home, db, job, cfg, false)
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	return func() { cancel(); wg.Wait() }
}

func ReadNativeReport(home, job string) (NativeReport, error) {
	if !NativeJob(job) {
		return NativeReport{}, errors.New("unknown built-in schedule")
	}
	raw, err := os.ReadFile(nativeReportPath(home, job))
	if err != nil {
		return NativeReport{}, err
	}
	var report NativeReport
	err = json.Unmarshal(raw, &report)
	return report, err
}

func nativeReportPath(home, job string) string {
	return filepath.Join(home, "schedule-reports", job+".json")
}

func writeNativeReport(home string, report NativeReport) error {
	target := nativeReportPath(home, report.Job)
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(target), ".report-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(report)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	return os.Rename(f.Name(), target)
}

func RunNativeSchedule(ctx context.Context, home, job string) (NativeReport, error) {
	return runNativeSchedule(ctx, home, job, loop.LoadConfig(home), true)
}

func runNativeSchedule(ctx context.Context, home, job string, cfg loop.Config, force bool) (NativeReport, error) {
	return runNativeScheduleWithStore(ctx, home, nil, job, cfg, force)
}

func runNativeScheduleWithStore(ctx context.Context, home string, db *store.Store, job string, cfg loop.Config, force bool) (NativeReport, error) {
	if !NativeJob(job) {
		return NativeReport{}, errors.New("unknown built-in schedule")
	}
	if job == UsageImportJob && cfg.ScheduledJobs.UsageImportInvalid {
		return NativeReport{}, errors.New("invalid scheduled_jobs.usage_import configuration")
	}
	ctx = runner.WithCompatibleCredentialEnv(ctx, home)
	now := time.Now().UTC()
	previous, _ := ReadNativeReport(home, job)
	if job == ModelCheckJob && !force && !usageDue(now, previous.At, cfg.ScheduledJobs.ModelCheck.Every) {
		return previous, nil
	}
	dir := filepath.Dir(nativeReportPath(home, job))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return NativeReport{}, err
	}
	lock, err := os.OpenFile(filepath.Join(dir, job+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return NativeReport{}, err
	}
	defer lock.Close()
	if err := tryNativeJobLock(lock); err != nil {
		return NativeReport{}, errors.New("schedule already running or lock unavailable")
	}
	previous, _ = ReadNativeReport(home, job)
	if job == ModelCheckJob && !force && !usageDue(now, previous.At, cfg.ScheduledJobs.ModelCheck.Every) {
		return previous, nil
	}
	owned := false
	if db == nil {
		var openErr error
		db, openErr = store.Open(filepath.Join(home, "cardex.db"))
		if openErr != nil {
			return NativeReport{}, openErr
		}
		owned = true
	}
	if owned {
		defer db.Close()
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		return NativeReport{}, err
	}
	report := NativeReport{Job: job, At: now, Results: []JobResult{}}
	if job == UsageImportJob {
		report.Results, err = runUsageImport(ctx, home, db, channels, cfg, previous, now, force)
		if err == nil && slices.Equal(previous.Results, report.Results) && !force {
			return previous, nil
		}
	} else {
		report.Results, err = runModelCheck(ctx, home, db, channels, now)
	}
	if err != nil || ctx.Err() != nil {
		return NativeReport{}, errors.Join(err, ctx.Err())
	}
	return report, writeNativeReport(home, report)
}

type usageTarget struct {
	channel model.Channel
	mapping quota.MappingConfirmation
}

func usageTargets(home string, channels []model.Channel) (map[string][]usageTarget, error) {
	mappings, err := quota.ListMappingConfirmations(home)
	if err != nil {
		return nil, err
	}
	groups := make(map[string][]model.Channel)
	for _, ch := range channels {
		key := quota.SubscriptionKey(ch.SourceGroup, ch.ID)
		groups[key] = append(groups[key], ch)
	}
	targets := make(map[string][]usageTarget)
	for _, m := range mappings {
		group := groups[m.Key]
		if len(group) == 0 || !quota.IsSubscriptionProvider(m.Provider) {
			continue
		}
		if slices.ContainsFunc(group, func(ch model.Channel) bool {
			return quota.MappingFingerprint(ch, m.Provider) != m.Fingerprint
		}) {
			continue
		}
		targets[m.Provider] = append(targets[m.Provider], usageTarget{group[0], m})
	}
	return targets, nil
}

func usageDue(now, last time.Time, every time.Duration) bool {
	return last.IsZero() || last.After(now) || now.Sub(last) >= every
}

func exhaustionRecheck(home string, targets []usageTarget, cfg loop.Config, provider string, now time.Time) bool {
	if len(targets) != 1 {
		return false
	}
	if !cfg.ScheduledJobs.NativeUsageEnabled(provider) {
		return false
	}
	ch := targets[0].channel
	pool := quota.PoolForChannel(home, ch)
	return len(quota.ActiveExhaustion(home, pool, now)) > 0
}

func runUsageImport(ctx context.Context, home string, db *store.Store, channels []model.Channel, cfg loop.Config, previous NativeReport, now time.Time, force bool) ([]JobResult, error) {
	targets, err := usageTargets(home, channels)
	if err != nil {
		return nil, err
	}
	var providers []string
	for p := range targets {
		providers = append(providers, p)
	}
	slices.Sort(providers)
	last := make(map[string][]JobResult)
	for _, result := range previous.Results {
		last[result.Provider] = append(last[result.Provider], result)
	}
	results := []JobResult{}
	for _, provider := range providers {
		recheck := !force && exhaustionRecheck(home, targets[provider], cfg, provider, now)
		var marked bool
		var models []string
		var pool quota.ExhaustionPool
		native := cfg.ScheduledJobs.NativeUsageEnabled(provider)
		probe := "native:" + now.UTC().Format(time.RFC3339Nano)
		if len(targets[provider]) == 1 {
			pool = quota.PoolForChannel(home, targets[provider][0].channel)
			marked = len(quota.SuspectedExhaustionBlocks(home, pool, now, !native)) != 0
		}
		if !force && marked && native {
			err := db.WithWriteTx(ctx, func(tx context.Context) error {
				var err error
				models, err = quota.ClaimNativeSuspectedExhaustion(home, pool, probe, now, time.Minute)
				return err
			})
			if err != nil {
				return nil, err
			}
		}
		probing := len(models) != 0
		every := cfg.ScheduledJobs.UsageEvery(provider)
		if recheck && cfg.ScheduledJobs.ExhaustionEvery > 0 {
			every = cfg.ScheduledJobs.ExhaustionEvery
		}
		if !force && marked && !probing && !recheck {
			results = append(results, last[provider]...)
			continue
		}
		if !force && !probing && len(last[provider]) > 0 && !usageDue(now, last[provider][0].At, every) {
			results = append(results, last[provider]...)
			continue
		}
		if len(targets[provider]) != 1 {
			results = append(results, JobResult{Provider: provider, Status: "ambiguous_subscription_mapping", At: now})
			continue
		}
		var snapshot *quota.Subscription
		var status, fallback string
		if recheck || probing {
			snapshot, status = collectNativeUsage(ctx, cfg, provider)
		} else {
			snapshot, status, fallback = collectUsage(ctx, cfg, provider)
		}
		if ctx.Err() != nil {
			return nil, errors.Join(ctx.Err(), finishNativePoolProbe(ctx, home, db, cfg, pool, models, probe, now))
		}
		if status != "collector_missing" {
			if channels, readErr := db.ListChannels(ctx); readErr == nil {
				current, targetErr := usageTargets(home, channels)
				if targetErr != nil {
					return nil, errors.Join(targetErr, finishNativePoolProbe(ctx, home, db, cfg, pool, models, probe, now))
				}
				for _, target := range targets[provider] {
					state := status
					if len(current[provider]) != 1 || current[provider][0].mapping != target.mapping {
						state = "mapping_changed"
					} else if snapshot != nil {
						saved := false
						err := db.WithWriteTx(ctx, func(tx context.Context) error {
							channels, err := db.ListChannels(tx)
							if err != nil {
								return err
							}
							current, err := usageTargets(home, channels)
							if err != nil {
								return err
							}
							if len(current[provider]) != 1 || current[provider][0].mapping != target.mapping {
								state = "mapping_changed"
								return nil
							}
							var saveErr error
							saved, saveErr = quota.SaveCollectedSubscription(home, target.channel.SourceGroup, target.channel.ID, *snapshot, time.Now(), cfg.SubscriptionRouting.MaxAge)
							if saveErr != nil || !saved {
								return saveErr
							}
							if err := quota.ObserveSnapshotExhaustion(home, target.channel, *snapshot, time.Now(), cfg.SubscriptionRouting.MaxAge); err != nil {
								return err
							}
							if status != quota.GrokBalanceExhausted {
								return nil
							}
							if err := quota.ObserveGrokBillingExhaustion(home, target.channel, *snapshot, time.Now(), cfg.SubscriptionRouting.MaxAge); err != nil {
								return err
							}
							for _, ch := range channels {
								if quota.SubscriptionKey(ch.SourceGroup, ch.ID) == target.mapping.Key &&
									quota.MappingFingerprint(ch, provider) == target.mapping.Fingerprint {
									if err := quota.SaveCollectedGrokExhaustion(home, ch, snapshot.CapturedAt, target.mapping); err != nil {
										return err
									}
								}
							}
							return nil
						})
						if err != nil {
							state = "save_failed"
						} else if !saved && state != "mapping_changed" {
							state = "older_snapshot"
						}
					}
					results = append(results, JobResult{Provider: provider, Channel: target.channel.ID, Status: state, FallbackReason: fallback, At: now})
				}
				if err := finishNativePoolProbe(ctx, home, db, cfg, pool, models, probe, now); err != nil {
					return nil, err
				}
				continue
			}
		}
		if status != "collector_missing" {
			status = "channel_read_failed"
		}
		results = append(results, JobResult{Provider: provider, Status: status, FallbackReason: fallback, At: now})
		if err := finishNativePoolProbe(ctx, home, db, cfg, pool, models, probe, now); err != nil {
			return nil, err
		}
	}
	return results, nil
}

func finishNativePoolProbe(ctx context.Context, home string, db *store.Store, cfg loop.Config, pool quota.ExhaustionPool, models []string, probe string, now time.Time) error {
	if len(models) == 0 {
		return nil
	}
	return db.WithWriteTx(context.WithoutCancel(ctx), func(tx context.Context) error {
		for _, name := range models {
			if err := quota.ObserveSuspectedExhaustion(home, pool, name, probe, now, false, false,
				cfg.SubscriptionRouting.SuspectedFailures, cfg.SubscriptionRouting.SuspectedRecheck); err != nil {
				return err
			}
		}
		return nil
	})
}

func collectUsage(ctx context.Context, cfg loop.Config, provider string) (*quota.Subscription, string, string) {
	native, fallback := collectNativeUsage(ctx, cfg, provider)
	if fallback != "" && fallback != "collector_missing" && fallback != unsupportedAGYVersion {
		return native, fallback, ""
	}
	snapshot, status := collectExternalUsage(ctx, cfg, provider)
	return snapshot, status, fallback
}

func collectNativeUsage(ctx context.Context, cfg loop.Config, provider string) (*quota.Subscription, string) {
	switch {
	case provider == "minimax" && cfg.ScheduledJobs.NativeMiniMax.Enabled:
		return collectMiniMax(ctx, cfg.ScheduledJobs.NativeMiniMax, cfg.SubscriptionRouting.MaxAge)
	case provider == "kimi" && cfg.ScheduledJobs.NativeKimi.Enabled:
		return collectKimi(ctx, cfg.ScheduledJobs.NativeKimi, cfg.SubscriptionRouting.MaxAge)
	case provider == "codex" && cfg.ScheduledJobs.NativeCodex.Enabled:
		return collectCodex(ctx, cfg.SubscriptionRouting.MaxAge)
	case provider == "grok" && cfg.ScheduledJobs.NativeGrok.Enabled:
		return collectGrok(ctx, cfg.SubscriptionRouting.MaxAge)
	case provider == "antigravity" && cfg.ScheduledJobs.NativeAntigravity.Enabled:
		return collectAntigravity(ctx, cfg.SubscriptionRouting.MaxAge)
	}
	return nil, ""
}

func collectExternalUsage(ctx context.Context, cfg loop.Config, provider string) (*quota.Subscription, string) {
	spec := cfg.ScheduledJobs
	expand := func(s string) string { return strings.ReplaceAll(s, "{provider}", provider) }
	var input io.Reader
	if spec.CollectorFile != "" {
		path := expand(spec.CollectorFile)
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, "collector_missing"
		}
		if err != nil || !info.Mode().IsRegular() {
			return nil, "collector_failed"
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, "collector_failed"
		}
		defer f.Close()
		input = f
	} else {
		argv := make([]string, len(spec.CollectorCommand))
		for i, arg := range spec.CollectorCommand {
			argv[i] = expand(arg)
		}
		if ((provider == "grok" && spec.NativeGrok.Enabled) ||
			(provider == "antigravity" && spec.NativeAntigravity.Enabled)) &&
			slices.Equal(spec.CollectorCommand, loop.DefaultConfig().ScheduledJobs.CollectorCommand) {
			argv = append(argv, "--source", "cli")
		}
		call, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		cmd := exec.CommandContext(call, argv[0], argv[1:]...)
		cmd.Env = proc.CompatibleChildEnv(call, os.Environ())
		out, err := boundedOutput(cmd)
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return nil, "collector_missing"
		}
		if call.Err() != nil {
			return nil, "collector_timeout"
		}
		if err != nil {
			return nil, "collector_failed"
		}
		input = bytes.NewReader(out)
	}
	sub, err := quota.ParseCodexBarWithAge(input, provider, time.Now(), cfg.SubscriptionRouting.MaxAge)
	if err != nil {
		return nil, "invalid_snapshot"
	}
	return &sub, sub.State
}

type limitedOutput struct {
	buf bytes.Buffer
}

func (o *limitedOutput) Bytes() []byte { return o.buf.Bytes() }

func (o *limitedOutput) Write(p []byte) (int, error) {
	if len(p) > collectorMaxOutput-o.buf.Len() {
		return 0, errors.New("output limit exceeded")
	}
	return o.buf.Write(p)
}

func boundedOutput(cmd *exec.Cmd) ([]byte, error) {
	out := new(limitedOutput)
	cmd.Stdout = out
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	return out.Bytes(), err
}
