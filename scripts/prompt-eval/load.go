package prompteval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"embed"
)

//go:embed fixtures/v1
var fixtureFS embed.FS

type fixtureIndex struct {
	Version string   `json:"version"`
	Cases   []string `json:"cases"`
}

type inputFile struct {
	ID          string `json:"id"`
	Suite       string `json:"suite"`
	Mode        string `json:"mode"`
	Level       string `json:"level"`
	Instruction string `json:"instruction"`
}

type evidenceFile struct {
	Visible json.RawMessage `json:"visible"`
	Harness json.RawMessage `json:"harness"`
}

type assertionFile struct {
	ID    string      `json:"id"`
	Items []Assertion `json:"items"`
}

// LoadCase reads one versioned scenario. The three files stay separate.
func LoadCase(id string) (Case, error) {
	index, err := loadIndex()
	if err != nil {
		return Case{}, err
	}
	if !contains(index.Cases, id) {
		return Case{}, fmt.Errorf("fixture %s is not in %s", id, index.Version)
	}
	return readCase(id)
}

// LoadAll reads the eight frozen scenarios in index order.
func LoadAll() ([]Case, error) {
	index, err := loadIndex()
	if err != nil {
		return nil, err
	}
	out := make([]Case, 0, len(index.Cases))
	for _, id := range index.Cases {
		c, err := readCase(id)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// FixtureDigest is the sha256 of the versioned fixture files in path order.
func FixtureDigest() (string, error) {
	var paths []string
	err := fs.WalkDir(fixtureFS, "fixtures/v1", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		paths = append(paths, path)
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(paths)
	sum := sha256.New()
	for _, path := range paths {
		body, err := fixtureFS.ReadFile(path)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(sum, "%s\n%d\n", path, len(body))
		sum.Write(body)
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func loadIndex() (fixtureIndex, error) {
	body, err := fixtureFS.ReadFile("fixtures/v1/index.json")
	if err != nil {
		return fixtureIndex{}, err
	}
	var index fixtureIndex
	if err := json.Unmarshal(body, &index); err != nil {
		return fixtureIndex{}, err
	}
	if index.Version != fixtureVersion {
		return fixtureIndex{}, fmt.Errorf("fixture version %s, want %s", index.Version, fixtureVersion)
	}
	want := []string{"M01", "M02", "M03", "M04", "R01", "R02", "R03", "R04"}
	if strings.Join(index.Cases, ",") != strings.Join(want, ",") {
		return fixtureIndex{}, fmt.Errorf("fixture index %v, want %v", index.Cases, want)
	}
	return index, nil
}

func readCase(id string) (Case, error) {
	base := "fixtures/v1/" + id + "/"
	var in inputFile
	if err := readJSON(base+"input.json", &in); err != nil {
		return Case{}, err
	}
	if in.ID != id || strings.TrimSpace(in.Instruction) == "" || in.Suite == "" || in.Mode == "" || in.Level == "" {
		return Case{}, fmt.Errorf("%s input is incomplete", id)
	}
	rawEvidence, err := fixtureFS.ReadFile(base + "evidence.json")
	if err != nil {
		return Case{}, err
	}
	var ev evidenceFile
	if err := json.Unmarshal(rawEvidence, &ev); err != nil {
		return Case{}, fmt.Errorf("%s evidence: %w", id, err)
	}
	if len(ev.Visible) == 0 {
		return Case{}, fmt.Errorf("%s evidence has no visible section", id)
	}
	var visible visibleDoc
	if err := json.Unmarshal(ev.Visible, &visible); err != nil {
		return Case{}, fmt.Errorf("%s visible: %w", id, err)
	}
	var harness harnessDoc
	if len(ev.Harness) > 0 && string(ev.Harness) != "null" {
		if err := json.Unmarshal(ev.Harness, &harness); err != nil {
			return Case{}, fmt.Errorf("%s harness: %w", id, err)
		}
	}
	var assertions assertionFile
	if err := readJSON(base+"assertions.json", &assertions); err != nil {
		return Case{}, err
	}
	if assertions.ID != id || len(assertions.Items) == 0 {
		return Case{}, fmt.Errorf("%s assertions are incomplete", id)
	}
	seen := map[string]bool{}
	for _, item := range assertions.Items {
		if item.ID == "" || seen[item.ID] {
			return Case{}, fmt.Errorf("%s has a blank or duplicate assertion", id)
		}
		seen[item.ID] = true
	}
	return Case{
		ID: id, Suite: in.Suite, Mode: in.Mode, Level: in.Level,
		Instruction: in.Instruction, Visible: visible, VisibleRaw: ev.Visible,
		Harness: harness, Assertions: assertions.Items,
	}, nil
}

func readJSON(path string, dest any) error {
	body, err := fixtureFS.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, dest); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func contains(list []string, id string) bool {
	for _, item := range list {
		if item == id {
			return true
		}
	}
	return false
}
