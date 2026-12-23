package sandbox

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Relocation is one approved symlink source -> target directory mapping
// configured under config.json "sandbox.approved_relocations".
type Relocation struct {
	Source string `json:"source"`
	Target string `json:"target"`
}

// Scope separates fixed roots (worktree, scratch, API ConfigDir) from
// runner-declared writable roots where only approved Relocations expand.
type Scope struct {
	FixedRoots  []string
	RunnerRoots []string
	Relocations []Relocation
	CardexHome  string
}

type sandboxFileConfig struct {
	ApprovedRelocations []Relocation `json:"approved_relocations"`
}

// LoadRelocations reads sandbox.approved_relocations from home/config.json.
// Missing config files or an absent/null "sandbox" section return nil, nil.
// Malformed JSON or invalid field types return an error so callers fail closed.
func LoadRelocations(home string) ([]Relocation, error) {
	if home == "" {
		return nil, nil
	}
	path := filepath.Join(home, "config.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("sandbox: read config %s: %w", path, err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("sandbox: parse config %s: %w", path, err)
	}
	raw, ok := top["sandbox"]
	if !ok {
		return nil, nil
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var cfg sandboxFileConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("sandbox: parse sandbox section in %s: %w", path, err)
	}
	return cfg.ApprovedRelocations, nil
}
