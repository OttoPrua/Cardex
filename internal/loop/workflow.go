package loop

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

// MaxWorkflowBytes bounds both imported files and exported JSON.
const MaxWorkflowBytes = 64 << 10

var workflowName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// WorkflowConfig contains only routing preferences and objective settings.
// In particular it cannot supply acceptance commands or other executable hooks.
type WorkflowConfig struct {
	SchemaVersion     int                    `json:"schema_version"`
	Name              string                 `json:"name"`
	Description       string                 `json:"description,omitempty"`
	Profile           *DispatchProfileConfig `json:"profile"`
	ObjectiveDefaults *WorkflowDefaults      `json:"objective_defaults,omitempty"`
	Shadowed          bool                   `json:"-"` // explicit config.json profile wins
}

type WorkflowDefaults struct {
	Events     string   `json:"events,omitempty"`
	Mode       string   `json:"mode,omitempty"`
	Review     string   `json:"review,omitempty"`
	FreezeMode string   `json:"freeze_mode,omitempty"`
	HardRules  []string `json:"hard_rules,omitempty"`
}

func (w *WorkflowConfig) validate(filename string) error {
	if w.SchemaVersion != 1 {
		return fmt.Errorf("schema_version must be 1")
	}
	if !workflowName.MatchString(w.Name) || filename != w.Name+".json" {
		return fmt.Errorf("name must be a safe slug matching the .json filename")
	}
	w.Description = strings.TrimSpace(w.Description)
	if len(w.Description) > 512 {
		return fmt.Errorf("description exceeds 512 bytes")
	}
	if w.Profile == nil {
		return fmt.Errorf("profile is required")
	}
	if invalid := w.Profile.normalize(); len(invalid) > 0 {
		return fmt.Errorf("invalid profile.kinds.%s: expected known kind, nonempty channel and model, and speed fast or empty", invalid[0])
	}
	if d := w.ObjectiveDefaults; d != nil {
		switch d.Events {
		case "", "on", "off", "blockers", "inherit":
		default:
			return fmt.Errorf("invalid objective_defaults.events %q", d.Events)
		}
		if d.Mode != "" && !model.ObjectiveMode(d.Mode).Valid() {
			return fmt.Errorf("invalid objective_defaults.mode %q", d.Mode)
		}
		if _, ok := model.ParseReviewMode(d.Review); !ok {
			return fmt.Errorf("invalid objective_defaults.review %q", d.Review)
		}
		if d.FreezeMode != "" && !model.FreezeMode(d.FreezeMode).Valid() {
			return fmt.Errorf("invalid objective_defaults.freeze_mode %q", d.FreezeMode)
		}
		rules, err := store.NormalizeHardRules(d.HardRules)
		if err != nil {
			return fmt.Errorf("objective_defaults.hard_rules: %w", err)
		}
		d.HardRules = rules
	}
	return nil
}

func readWorkflow(path string) (WorkflowConfig, []byte, error) {
	var w WorkflowConfig
	info, err := os.Lstat(path)
	if err != nil {
		return w, nil, err
	}
	if !info.Mode().IsRegular() {
		return w, nil, fmt.Errorf("expected a regular workflow file, symlinks are not allowed")
	}
	if info.Size() > MaxWorkflowBytes {
		return w, nil, fmt.Errorf("workflow exceeds 64 KiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return w, nil, err
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		return w, nil, fmt.Errorf("workflow changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxWorkflowBytes+1))
	if err != nil {
		return w, nil, err
	}
	if len(data) > MaxWorkflowBytes {
		return w, nil, fmt.Errorf("workflow exceeds 64 KiB")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&w); err != nil {
		return w, nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return w, nil, fmt.Errorf("unexpected trailing JSON after workflow")
	}
	err = w.validate(filepath.Base(path))
	return w, data, err
}

func workflowDir(home string) (string, error) {
	dir := filepath.Join(home, "workflows")
	info, err := os.Lstat(dir)
	if err == nil && !info.IsDir() {
		return dir, fmt.Errorf("workflows must be a directory, symlinks are not allowed")
	}
	return dir, err
}

func mergeWorkflows(cfg *Config, home string, explicit map[string]json.RawMessage) {
	dir, err := workflowDir(home)
	if os.IsNotExist(err) {
		return
	}
	var entries []os.DirEntry
	if err == nil {
		entries, err = os.ReadDir(dir) // sorted by filename
	}
	if err != nil {
		cfg.Warnings = append(cfg.Warnings, err.Error())
		return
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		w, _, err := readWorkflow(filepath.Join(dir, entry.Name()))
		if err != nil {
			cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("workflows/%s: %v", entry.Name(), err))
			continue
		}
		if _, w.Shadowed = explicit[w.Name]; w.Shadowed {
			cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("config.json dispatch_profiles.%s takes precedence over workflows/%s", w.Name, entry.Name()))
		} else {
			if cfg.DispatchProfiles == nil {
				cfg.DispatchProfiles = make(map[string]DispatchProfileConfig)
			}
			cfg.DispatchProfiles[w.Name] = *w.Profile
		}
		cfg.Workflows = append(cfg.Workflows, w)
	}
}

// ApplyWorkflow validates and publishes one snapshot and returns the same
// workflow and warnings for display. A profile with the same name is not enough.
// A zero time selects the live clock at publication.
func ApplyWorkflow(home, name string, now time.Time) (WorkflowConfig, []string, error) {
	if now.IsZero() {
		return applyWorkflow(home, name, time.Now)
	}
	return applyWorkflow(home, name, func() time.Time { return now })
}

func applyWorkflow(home, name string, now func() time.Time) (WorkflowConfig, []string, error) {
	if !workflowName.MatchString(name) {
		return WorkflowConfig{}, nil, fmt.Errorf("invalid workflow name %q", name)
	}
	// Hold the same lock as import and config writers through rename/link.
	// Keep the file checks to detect outside edits during snapshot loading.
	unlock, err := store.LockConfig(home)
	if err != nil {
		if os.IsNotExist(err) {
			return WorkflowConfig{}, nil, unknownWorkflow(name)
		}
		return WorkflowConfig{}, nil, err
	}
	defer unlock()
	check, err := workflowFileCheck(home, name)
	if err != nil {
		if os.IsNotExist(err) {
			return WorkflowConfig{}, nil, unknownWorkflow(name)
		}
		return WorkflowConfig{}, nil, err
	}
	top, err := readConfigTop(home)
	if err != nil {
		return WorkflowConfig{}, nil, err
	}
	cfg := configFromTop(home, top)
	for _, w := range cfg.Workflows {
		if w.Name != name {
			continue
		}
		if w.Shadowed {
			return WorkflowConfig{}, nil, fmt.Errorf("workflow %q is shadowed by config.json dispatch_profiles", name)
		}
		beforePublish := func() error {
			if err := check(); err != nil {
				return err
			}
			if w.Profile.ExpiresAt != nil && !now().Before(*w.Profile.ExpiresAt) {
				return fmt.Errorf("workflow %q has expired", name)
			}
			return nil
		}
		if err := patchActiveProfile(home, name, top, beforePublish); err != nil {
			return WorkflowConfig{}, nil, err
		}
		return w, cfg.Warnings, nil
	}
	return WorkflowConfig{}, nil, unknownWorkflow(name)
}

func unknownWorkflow(name string) error {
	return fmt.Errorf("unknown or invalid workflow %q (see workflow list for warnings)", name)
}

// Capture file identities through open handles before loading and check again
// immediately before publication. A missing config is protected by os.Link.
func workflowFileCheck(home, name string) (func() error, error) {
	dir, err := workflowDir(home)
	if err != nil {
		return nil, err
	}
	template := filepath.Join(dir, name+".json")
	config := filepath.Join(home, "config.json")
	w, err := snapshotFileInfo(template, true)
	if err != nil {
		return nil, err
	}
	c, err := snapshotFileInfo(config, false)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	unchanged := func(before, after os.FileInfo) bool {
		return before != nil && after != nil && os.SameFile(before, after) &&
			before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
	}
	return func() error {
		if after, err := snapshotFileInfo(template, true); err != nil || !unchanged(w, after) {
			return fmt.Errorf("workflow %q changed while applying", name)
		}
		after, err := snapshotFileInfo(config, false)
		if c == nil && os.IsNotExist(err) {
			return nil
		}
		if err != nil || !unchanged(c, after) {
			return fmt.Errorf("config.json changed while applying workflow")
		}
		return nil
	}, nil
}

func snapshotFileInfo(path string, regular bool) (os.FileInfo, error) {
	if regular {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return info, err
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

// ImportWorkflow installs the exact bytes validated above, never re-opening
// the source or copying its profile into config.json.
func ImportWorkflow(home, path string, force bool) (string, error) {
	w, data, err := readWorkflow(path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(home, 0700); err != nil {
		return "", err
	}
	unlock, err := store.LockConfig(home)
	if err != nil {
		return "", err
	}
	defer unlock()
	top, err := readConfigTop(home)
	if err != nil {
		return "", err
	}
	profiles, err := explicitProfiles(top)
	if err != nil {
		return "", err
	}
	if _, found := profiles[w.Name]; found {
		return "", fmt.Errorf("config.json already declares dispatch_profiles.%s", w.Name)
	}
	dir, err := workflowDir(home)
	if os.IsNotExist(err) {
		err = os.MkdirAll(dir, 0700)
	}
	if err != nil {
		return "", err
	}
	dst := filepath.Join(dir, w.Name+".json")
	if force {
		if info, err := os.Lstat(dst); err == nil && !info.Mode().IsRegular() {
			return "", fmt.Errorf("refusing to replace non-regular workflow %q", w.Name)
		} else if err != nil && !os.IsNotExist(err) {
			return "", err
		}
	}
	if err := writeProfileFile(dst, data, 0600, force, nil); err != nil {
		if !force && os.IsExist(err) {
			return "", fmt.Errorf("workflow %q already exists (use --force to replace)", w.Name)
		}
		return "", err
	}
	return w.Name, nil
}
