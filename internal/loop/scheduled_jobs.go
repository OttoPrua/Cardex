package loop

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/quota"
)

type ScheduledJobConfig struct {
	Enabled bool
	Every   time.Duration
}

type ScheduledJobsConfig struct {
	UsageImport, ModelCheck ScheduledJobConfig
	UsageImportInvalid      bool
	ProviderEvery           map[string]time.Duration
	ExhaustionEvery         time.Duration
	CollectorCommand        []string
	CollectorFile           string
	NativeMiniMax           MiniMaxCollectorConfig
	NativeKimi              KimiCollectorConfig
	NativeCodex             CodexCollectorConfig
	NativeGrok              GrokCollectorConfig
	NativeAntigravity       AntigravityCollectorConfig
}

func (c ScheduledJobsConfig) NativeUsageEnabled(provider string) bool {
	switch provider {
	case "minimax":
		return c.NativeMiniMax.Enabled
	case "kimi":
		return c.NativeKimi.Enabled
	case "codex":
		return c.NativeCodex.Enabled
	case "grok":
		return c.NativeGrok.Enabled
	case "antigravity":
		return c.NativeAntigravity.Enabled
	default:
		return false
	}
}

type AntigravityCollectorConfig struct {
	Enabled bool `json:"enabled"`
}

type GrokCollectorConfig struct {
	Enabled bool `json:"enabled"`
}

type CodexCollectorConfig struct {
	Enabled bool `json:"enabled"`
}

type KimiCollectorConfig struct {
	Enabled    bool   `json:"enabled"`
	Region     string `json:"region"`
	APIKeyFile string `json:"api_key_file"`
}

func (c KimiCollectorConfig) valid() bool {
	return (c.Region == "" || c.Region == "cn" || c.Region == "global") &&
		(c.APIKeyFile == "" || filepath.IsAbs(c.APIKeyFile))
}

type MiniMaxCollectorConfig struct {
	Enabled    bool   `json:"enabled"`
	Region     string `json:"region"`
	APIKeyFile string `json:"api_key_file"`
}

func (c MiniMaxCollectorConfig) valid() bool {
	return (c.Region == "" || c.Region == "global" || c.Region == "cn") &&
		(c.APIKeyFile == "" || filepath.IsAbs(c.APIKeyFile))
}

func defaultScheduledJobs() ScheduledJobsConfig {
	return ScheduledJobsConfig{
		UsageImport:      ScheduledJobConfig{Every: 10 * time.Minute},
		ExhaustionEvery:  15 * time.Minute,
		ModelCheck:       ScheduledJobConfig{Every: 7 * 24 * time.Hour},
		CollectorCommand: []string{"codexbar", "usage", "--provider", "{provider}", "--format", "json"},
	}
}

func (c ScheduledJobsConfig) UsageEvery(provider string) time.Duration {
	if every := c.ProviderEvery[provider]; every > 0 {
		return every
	}
	return c.UsageImport.Every
}

func applyScheduledJobs(cfg *Config, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var jobs map[string]json.RawMessage
	if err := json.Unmarshal(raw, &jobs); err != nil || jobs == nil {
		cfg.ScheduledJobs.UsageImportInvalid = true
		cfg.Warnings = append(cfg.Warnings, "invalid scheduled_jobs")
		return
	}
	for name, value := range jobs {
		var body struct {
			Enabled         bool              `json:"enabled"`
			Every           string            `json:"every"`
			ProviderEvery   map[string]string `json:"provider_every"`
			ExhaustionEvery string            `json:"exhaustion_every"`
			Command         []string          `json:"command"`
			File            string            `json:"file"`
			Native          struct {
				MiniMax     MiniMaxCollectorConfig     `json:"minimax"`
				Kimi        KimiCollectorConfig        `json:"kimi"`
				Codex       CodexCollectorConfig       `json:"codex"`
				Grok        GrokCollectorConfig        `json:"grok"`
				Antigravity AntigravityCollectorConfig `json:"antigravity"`
			} `json:"native"`
		}
		every := time.Duration(0)
		switch name {
		case "usage_import":
			every = cfg.ScheduledJobs.UsageImport.Every
		case "model_check":
			every = cfg.ScheduledJobs.ModelCheck.Every
		}
		body.Every = every.String()
		err := json.Unmarshal(value, &body)
		interval, parseErr := time.ParseDuration(body.Every)
		if err != nil || parseErr != nil || interval < time.Minute || every == 0 || !body.Native.MiniMax.valid() || !body.Native.Kimi.valid() ||
			len(body.Command) > 0 && body.File != "" ||
			body.Command != nil && (len(body.Command) == 0 || strings.TrimSpace(body.Command[0]) == "") {
			cfg.Warnings = append(cfg.Warnings, "invalid scheduled_jobs."+name)
			if name == "usage_import" {
				cfg.ScheduledJobs.UsageImportInvalid = true
			}
			continue
		}
		job := ScheduledJobConfig{Enabled: body.Enabled, Every: interval}
		if name == "model_check" {
			cfg.ScheduledJobs.ModelCheck = job
			continue
		}
		cfg.ScheduledJobs.UsageImport = job
		if body.ExhaustionEvery != "" {
			d, err := time.ParseDuration(body.ExhaustionEvery)
			if err != nil || d < time.Minute {
				cfg.Warnings = append(cfg.Warnings, "invalid scheduled_jobs.usage_import.exhaustion_every")
			} else {
				cfg.ScheduledJobs.ExhaustionEvery = d
			}
		}
		if body.Command != nil {
			cfg.ScheduledJobs.CollectorCommand = body.Command
		}
		cfg.ScheduledJobs.CollectorFile = body.File
		cfg.ScheduledJobs.NativeMiniMax = body.Native.MiniMax
		cfg.ScheduledJobs.NativeKimi = body.Native.Kimi
		cfg.ScheduledJobs.NativeCodex = body.Native.Codex
		cfg.ScheduledJobs.NativeGrok = body.Native.Grok
		cfg.ScheduledJobs.NativeAntigravity = body.Native.Antigravity
		cfg.ScheduledJobs.ProviderEvery = make(map[string]time.Duration)
		for provider, raw := range body.ProviderEvery {
			d, err := time.ParseDuration(raw)
			if err != nil || d < time.Minute || !quota.IsSubscriptionProvider(provider) {
				cfg.Warnings = append(cfg.Warnings, "invalid scheduled_jobs.usage_import.provider_every entry")
				continue
			}
			cfg.ScheduledJobs.ProviderEvery[provider] = d
		}
	}
}
