package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/prompt"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

type DispatchProfileConfig struct {
	Kinds       map[model.CardKind]model.Route `json:"kinds"`
	ReviewFocus string                         `json:"review_focus,omitempty"`
	ExpiresAt   *time.Time                     `json:"expires_at,omitempty"`
}

func applyDispatchProfiles(cfg *Config, top map[string]json.RawMessage) {
	if raw := top["active_profile"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &cfg.ActiveProfile); err != nil {
			cfg.Warnings = append(cfg.Warnings, "invalid active_profile")
		}
		cfg.ActiveProfile = strings.TrimSpace(cfg.ActiveProfile)
	}
	var profiles map[string]json.RawMessage
	if raw := top["dispatch_profiles"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &profiles); err != nil {
			cfg.Warnings = append(cfg.Warnings, "invalid dispatch_profiles")
			return
		}
		cfg.DispatchProfiles = make(map[string]DispatchProfileConfig, len(profiles))
	}
	for name, raw := range profiles {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		var profile *DispatchProfileConfig
		if name == "" || name != strings.TrimSpace(name) || dec.Decode(&profile) != nil || profile == nil {
			cfg.Warnings = append(cfg.Warnings, "invalid dispatch_profiles."+name)
			continue
		}
		for kind, preferred := range profile.Kinds {
			preferred.Channel = strings.TrimSpace(preferred.Channel)
			preferred.Model = strings.TrimSpace(preferred.Model)
			if !kindKnown(kind) || preferred.Channel == "" || preferred.Model == "" {
				cfg.Warnings = append(cfg.Warnings, "invalid dispatch_profiles."+name+".kinds."+string(kind))
				delete(profile.Kinds, kind)
				continue
			}
			profile.Kinds[kind] = preferred
		}
		profile.ReviewFocus = prompt.NormalizeReviewFocus(profile.ReviewFocus)
		cfg.DispatchProfiles[name] = *profile
	}
	if cfg.ActiveProfile != "" && cfg.DispatchProfile(cfg.ActiveProfile) == nil {
		cfg.Warnings = append(cfg.Warnings, "unknown active_profile "+cfg.ActiveProfile)
	}
}

func (c Config) DispatchProfile(name string) *route.DispatchProfile {
	p, ok := c.DispatchProfiles[name]
	if !ok {
		return nil
	}
	return &route.DispatchProfile{Name: name, Kinds: p.Kinds, ExpiresAt: p.ExpiresAt}
}

// Resolve the name before checking expiry. An expired override falls back to
// ordinary routing, even when the global profile is still active.
func (c Config) EffectiveProfile(ctx context.Context, db *store.Store, objective string) (*route.DispatchProfile, error) {
	name := c.ActiveProfile
	if len(c.DispatchProfiles) > 0 && db != nil && objective != "" {
		override, err := db.ObjectiveProfile(ctx, objective)
		if err != nil {
			return nil, err
		}
		if override != "" {
			name = override
		}
	}
	return c.DispatchProfile(name), nil
}

// SetActiveProfile validates and patches the same config snapshot. Only an
// explicit set/clear writes the file, never expiry or profile resolution.
func SetActiveProfile(home, name string) error {
	path := filepath.Join(home, "config.json")
	info, err := os.Stat(path)
	if os.IsNotExist(err) && name == "" {
		return nil
	}
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return fmt.Errorf("invalid config.json")
	}
	if name == "" {
		if _, ok := top["active_profile"]; !ok {
			return nil
		}
		delete(top, "active_profile")
	} else {
		var cfg Config
		applyDispatchProfiles(&cfg, top)
		if cfg.DispatchProfile(name) == nil {
			return fmt.Errorf("unknown dispatch profile %q", name)
		}
		top["active_profile"], err = json.Marshal(name)
		if err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(home, ".config-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	if err = enc.Encode(top); err == nil {
		err = tmp.Chmod(info.Mode().Perm())
	}
	if closeErr := tmp.Close(); err != nil {
		return err
	} else if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), path)
}
