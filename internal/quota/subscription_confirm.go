package quota

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

// MappingFingerprint is the hex sha256 of runner|engine_profile|source_group|provider.
// Models, concurrency, redline, health, and family are not part of the mapping.
func MappingFingerprint(ch model.Channel, provider string) string {
	sum := sha256.Sum256([]byte(string(ch.Runner) + "|" + ch.EngineProfile + "|" + ch.SourceGroup + "|" + provider))
	return fmt.Sprintf("%x", sum)
}

// SaveMappingConfirmation writes confirm-<sha256(key)>.json for the channel's subscription key.
// The directory is 0700 and the file is 0600. The write is atomic.
// It does not read or delete a usage snapshot. An unknown provider is rejected.
// Confirming again for the same key replaces the previous file.
func SaveMappingConfirmation(home string, ch model.Channel, provider string, confirmedAt time.Time) (MappingConfirmation, error) {
	if !IsSubscriptionProvider(provider) {
		return MappingConfirmation{}, errors.New("unknown subscription provider")
	}
	m := MappingConfirmation{
		Key:         SubscriptionKey(ch.SourceGroup, ch.ID),
		Provider:    provider,
		Fingerprint: MappingFingerprint(ch, provider),
		ConfirmedAt: confirmedAt,
	}
	old, err := readMappingConfirmation(home, m.Key)
	if err == nil && mappingDecision(old, m.Key, provider, ch) == "" {
		m.PoolID = old.poolIdentity()
		if provider == "grok" {
			m.GrokHoldID = old.grokHoldIdentity()
		}
	} else {
		m.PoolID = rand.Text()
		if provider == "grok" {
			m.GrokHoldID = rand.Text()
		}
	}
	if err := writeMappingConfirmation(home, m); err != nil {
		return MappingConfirmation{}, err
	}
	return m, nil
}

func (m MappingConfirmation) poolIdentity() string {
	if m.PoolID != "" {
		return m.PoolID
	}
	return m.Fingerprint + ":" + m.ConfirmedAt.UTC().Format(time.RFC3339Nano)
}

func (m MappingConfirmation) grokHoldIdentity() string {
	if m.GrokHoldID != "" {
		return m.GrokHoldID
	}
	return m.ConfirmedAt.UTC().Format(time.RFC3339Nano)
}

// RevokeMappingConfirmation removes the confirmation for the channel's current subscription key.
// A missing file is not an error. The usage snapshot is left in place.
func RevokeMappingConfirmation(home string, ch model.Channel) error {
	err := os.Remove(mappingPath(home, SubscriptionKey(ch.SourceGroup, ch.ID)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// ListMappingConfirmations reads confirm-*.json under subscription-usage.
// A missing directory returns an empty slice and creates nothing.
// Results are ordered by key.
func ListMappingConfirmations(home string) ([]MappingConfirmation, error) {
	dir := filepath.Join(home, "subscription-usage")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return []MappingConfirmation{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]MappingConfirmation, 0)
	for _, entry := range entries {
		if entry.IsDir() || !isConfirmName(entry.Name()) {
			continue
		}
		m, err := readConfirmFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", entry.Name(), err)
		}
		if m == nil {
			continue
		}
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func writeMappingConfirmation(home string, m MappingConfirmation) error {
	return writeSubscriptionRecord(mappingPath(home, m.Key), ".confirm-*", m)
}

func writeSubscriptionRecord(path, pattern string, value any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := json.NewEncoder(f).Encode(value); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readConfirmFile(path string) (*MappingConfirmation, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, subscriptionMaxBytes+1))
	if err != nil || len(b) > subscriptionMaxBytes {
		return nil, errors.New("invalid mapping confirmation")
	}
	var m MappingConfirmation
	if json.Unmarshal(b, &m) != nil {
		return nil, errors.New("invalid mapping confirmation")
	}
	return &m, nil
}

func isConfirmName(name string) bool {
	const prefix = "confirm-"
	const suffix = ".json"
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
		return false
	}
	hex := name[len(prefix) : len(name)-len(suffix)]
	if len(hex) != sha256.Size*2 {
		return false
	}
	for _, c := range hex {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f':
		default:
			return false
		}
	}
	return true
}
