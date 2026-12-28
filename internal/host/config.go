package host

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/OttoPrua/Cardex/internal/runner"
)

type fileConfig struct {
	Host struct {
		IdleTimeout json.RawMessage `json:"idle_timeout"`
	} `json:"host"`
	Engines map[string]json.RawMessage `json:"engines"`
	// Browser configures the Chrome that browser cards get (see browser.go).
	Browser struct {
		Chrome string `json:"chrome"`
	} `json:"browser"`
	// GrokApproval opts grok launches into an unattended approval mode.
	// Absent means the built-in behavior. See docs/grok-approval.md.
	GrokApproval struct {
		Channels   map[string]runner.GrokApproval `json:"channels"`
		Objectives map[string]runner.GrokApproval `json:"objectives"`
	} `json:"grok_approval"`
	// ProgressEvents lets the host persist structured progress, blocked, and
	// decision_required lines from executor output. Absent or false keeps the
	// existing capture path, harvest, and result file behavior.
	ProgressEvents   bool                    `json:"progress_events"`
	ChannelSpeedRaw  json.RawMessage         `json:"channel_speed_args,omitempty"`
	ChannelSpeedArgs runner.ChannelSpeedArgs `json:"-"`
	speedWarnings    []string
	invalid          bool
	loaded           bool
}

func (cfg fileConfig) idleTimeout() time.Duration {
	var value string
	if cfg.invalid || json.Unmarshal(cfg.Host.IdleTimeout, &value) != nil {
		return 0
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

func loadConfig(home string) fileConfig {
	data, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		return fileConfig{}
	}
	var cfg fileConfig
	if json.Unmarshal(data, &cfg) != nil {
		cfg.invalid = true
		return cfg
	}
	cfg.loaded = true
	raw := bytes.TrimSpace(cfg.ChannelSpeedRaw)
	if len(raw) == 0 || string(raw) == "null" {
		return cfg
	}
	var parsed runner.ChannelSpeedArgs
	if err := json.Unmarshal(raw, &parsed); err != nil {
		cfg.speedWarnings = append(cfg.speedWarnings, "invalid channel_speed_args")
		return cfg
	}
	clean, warnings := runner.SanitizeChannelSpeedArgs(parsed)
	cfg.ChannelSpeedArgs = clean
	cfg.speedWarnings = append(cfg.speedWarnings, warnings...)
	return cfg
}

// LoadSpeedArgs returns sanitized channel speed argv and any rejection warnings.
// A rejected flag does not mark the rest of config.json invalid.
func LoadSpeedArgs(home string) (runner.ChannelSpeedArgs, []string) {
	cfg := loadConfig(home)
	if cfg.invalid {
		return nil, []string{"config.json ignored"}
	}
	return cfg.ChannelSpeedArgs, append([]string(nil), cfg.speedWarnings...)
}

// resolveEngineProfile returns the profile JSON for a non-empty engines name.
// A missing file, an unknown name, and a value that is not a profile object
// produce different reasons. A preset still resolves when the file has no entry.
func resolveEngineProfile(cfg fileConfig, name string) ([]byte, string) {
	return runner.ResolveEngineJSON(cfg.invalid, cfg.loaded, cfg.Engines, name)
}

// resolveGrokApproval picks the approval policy for one grok launch. An
// objective entry wins over a channel entry; neither keeps the default. An
// unreadable config.json keeps the default too, because widening must be an
// explicit, parsed choice. A configured but invalid entry returns a reason so
// the card is handed back instead of launching with a policy nobody chose.
func resolveGrokApproval(cfg fileConfig, channelID, objectiveID string) (runner.GrokApproval, string) {
	if !cfg.loaded || cfg.invalid {
		return runner.GrokApproval{}, ""
	}
	a, ok := cfg.GrokApproval.Objectives[objectiveID]
	where := "objective " + objectiveID
	if objectiveID == "" || !ok {
		a, ok = cfg.GrokApproval.Channels[channelID]
		where = "channel " + channelID
	}
	if !ok {
		return runner.GrokApproval{}, ""
	}
	if err := a.Validate(); err != nil {
		return runner.GrokApproval{}, "config.json grok_approval for " + where + ": " + err.Error()
	}
	return a, ""
}
