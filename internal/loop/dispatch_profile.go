package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

func (p *DispatchProfileConfig) normalize() []model.CardKind {
	var invalid []model.CardKind
	for kind, preferred := range p.Kinds {
		preferred.Channel = strings.TrimSpace(preferred.Channel)
		preferred.Model = strings.TrimSpace(preferred.Model)
		speed, speedErr := model.NormalizeSpeed(preferred.Speed)
		if !kindKnown(kind) || preferred.Channel == "" || preferred.Model == "" || speedErr != nil {
			invalid = append(invalid, kind)
			delete(p.Kinds, kind)
			continue
		}
		preferred.Speed = speed
		p.Kinds[kind] = preferred
	}
	p.ReviewFocus = prompt.NormalizeReviewFocus(p.ReviewFocus)
	return invalid
}

func explicitProfiles(top map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	var profiles map[string]json.RawMessage
	if raw := top["dispatch_profiles"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &profiles); err != nil || profiles == nil {
			return nil, fmt.Errorf("invalid dispatch_profiles")
		}
	}
	return profiles, nil
}

func applyDispatchProfiles(cfg *Config, home string, top map[string]json.RawMessage) error {
	profiles, err := explicitProfiles(top)
	if err != nil {
		// Without the explicit names we cannot tell which workflows are shadowed.
		return err
	}
	if raw := top["active_profile"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &cfg.ActiveProfile); err != nil {
			cfg.Warnings = append(cfg.Warnings, "invalid active_profile")
		}
		cfg.ActiveProfile = strings.TrimSpace(cfg.ActiveProfile)
	}
	if profiles != nil {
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
		for _, kind := range profile.normalize() {
			cfg.Warnings = append(cfg.Warnings, "invalid dispatch_profiles."+name+".kinds."+string(kind))
		}
		cfg.DispatchProfiles[name] = *profile
	}
	mergeWorkflows(cfg, home, profiles)
	if cfg.ActiveProfile != "" && cfg.DispatchProfile(cfg.ActiveProfile) == nil {
		cfg.Warnings = append(cfg.Warnings, "unknown active_profile "+cfg.ActiveProfile)
	}
	return nil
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
	unlock, err := store.LockConfig(home)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if name == "" {
				return nil
			}
			return fmt.Errorf("unknown dispatch profile %q", name)
		}
		return err
	}
	defer unlock()
	top, err := readConfigTop(home)
	if err != nil {
		return err
	}
	if name != "" {
		var cfg Config
		if err := applyDispatchProfiles(&cfg, home, top); err != nil {
			return err
		}
		if cfg.DispatchProfile(name) == nil {
			return fmt.Errorf("unknown dispatch profile %q", name)
		}
	}
	return patchActiveProfile(home, name, top, nil)
}

func patchActiveProfile(home, name string, top map[string]json.RawMessage, beforePublish func() error) error {
	path := filepath.Join(home, "config.json")
	mode := os.FileMode(0600)
	replace := top != nil
	if replace {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		mode = info.Mode().Perm()
	} else {
		top = make(map[string]json.RawMessage)
	}
	if name == "" {
		if _, ok := top["active_profile"]; !ok {
			return nil
		}
		delete(top, "active_profile")
	} else {
		active, err := json.Marshal(name)
		if err != nil {
			return err
		}
		top["active_profile"] = active
	}
	// An existing empty or whitespace-only file is not a JSON object. Leave
	// its bytes in place instead of publishing over them.
	if replace {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(data)) == 0 {
			return fmt.Errorf("config.json unparsable")
		}
	}
	data, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return err
	}
	return writeProfileFile(path, append(data, '\n'), mode, replace, beforePublish)
}

func writeProfileFile(path string, data []byte, mode os.FileMode, replace bool, beforePublish func() error) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".profile-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Chmod(mode)
	}
	if closeErr := tmp.Close(); err != nil {
		return err
	} else if closeErr != nil {
		return closeErr
	}
	if beforePublish != nil {
		if err := beforePublish(); err != nil {
			return err
		}
	}
	if replace {
		return os.Rename(tmp.Name(), path)
	}
	// Publish the complete file only if the destination is still absent.
	return os.Link(tmp.Name(), path)
}
