package sched

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/store"
)

var progressSafe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
var progressDevice = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[1-9]|lpt[1-9])($|\.)`)

func progressFilename(id string) string {
	if progressSafe.MatchString(id) && !strings.Contains(id, "..") && !progressDevice.MatchString(id) && !strings.EqualFold(id, "index") {
		return id + ".json"
	}
	return progressEncoded(id)
}

func progressEncoded(id string) string {
	sum := sha256.Sum256([]byte(id))
	// Leading underscore keeps encoded names disjoint from verbatim IDs.
	return fmt.Sprintf("_obj-%x.json", sum[:8])
}

func atomicProgress(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".progress-*")
	if err != nil {
		return err
	}
	src := f.Name()
	defer os.Remove(src)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return replaceProgress(src, path)
}

type progressEntry struct {
	ID      string `json:"id"`
	File    string `json:"file"`
	Project string `json:"project"`
	Status  string `json:"status"`
	Active  int    `json:"active"`
	Blocked int    `json:"blocked"`
	Pending int    `json:"pending_questions"`
	Updated string `json:"updated_at"`
}

type progressIndex struct {
	Version    int             `json:"version"`
	Generated  string          `json:"generated_at"`
	Objectives []progressEntry `json:"objectives"`
}

type progressDocument struct {
	Version   int    `json:"version"`
	Generated string `json:"generated_at"`
	store.ProgressSnapshot
}

func (d progressDocument) entry(file string) progressEntry {
	return progressEntry{
		ID: d.Objective.ID, File: file, Project: d.Objective.Project, Status: d.Objective.Status,
		Active: len(d.Active), Blocked: len(d.Blocked), Pending: len(d.Questions), Updated: d.Generated,
	}
}

type progressCache struct {
	entry progressEntry
	hash  [32]byte
}

type progressLedger struct {
	watcher   *store.ProgressWatcher
	mark      store.ProgressMark
	files     map[string]progressCache
	indexHash [32]byte
}

func (l *progressLedger) close() {
	if l.watcher != nil {
		_ = l.watcher.Close()
	}
}

func progressHash(v any) ([32]byte, error) {
	b, err := json.Marshal(v)
	return sha256.Sum256(b), err
}

// On restart only reuse cached output metadata. Never accept a path from
// disk unless it matches a filename computed from the ID.
func (l *progressLedger) load(dir string) error {
	files := make(map[string]progressCache)
	data, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var idx progressIndex
	if json.Unmarshal(data, &idx) == nil && idx.Version == 1 {
		for _, e := range idx.Objectives {
			if e.File != progressFilename(e.ID) && e.File != progressEncoded(e.ID) {
				continue
			}
			b, err := os.ReadFile(filepath.Join(dir, e.File))
			var doc progressDocument
			if err != nil || json.Unmarshal(b, &doc) != nil || doc.Version != 1 || doc.Objective.ID != e.ID {
				continue
			}
			h, err := progressHash(doc.ProgressSnapshot)
			if err != nil {
				return err
			}
			files[e.ID] = progressCache{doc.entry(e.File), h}
		}
		l.indexHash, err = progressHash(idx.Objectives)
		if err != nil {
			return err
		}
	}
	l.files = files
	return nil
}

func (l *progressLedger) syncProgressLedger(ctx context.Context, db *store.Store, home string) error {
	if db == nil {
		return nil
	}
	if l.watcher == nil {
		w, err := db.NewProgressWatcher(ctx)
		if err != nil {
			return err
		}
		l.watcher = w
	}
	mark, err := l.watcher.Mark(ctx)
	if err != nil {
		return err
	}
	unchanged := mark == l.mark && l.files != nil
	if unchanged && l.indexHash == ([32]byte{}) && len(l.files) == 0 {
		return nil
	}
	dir := filepath.Join(home, "progress")
	if info, err := os.Lstat(dir); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory", dir)
		}
		if unchanged {
			return nil
		}
	} else if errors.Is(err, os.ErrNotExist) {
		// Retry even if rebuilding fails without a database change.
		l.mark = store.ProgressMark{}
		l.files = nil
		l.indexHash = [32]byte{}
	} else {
		return err
	}
	if l.files == nil {
		if err := l.load(dir); err != nil {
			return err
		}
	}
	previous := make(map[string]string, len(l.files))
	for id, c := range l.files {
		previous[id] = c.entry.Status
	}
	snapshots, err := db.ProgressSnapshots(ctx, previous, ownerOnlyQuestion)
	if err != nil {
		return err
	}
	if len(snapshots) > 0 {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if len(snapshots) > 0 || len(l.files) > 0 || l.indexHash != ([32]byte{}) {
		if err := l.publish(dir, now, snapshots); err != nil {
			return err
		}
	}
	l.mark = mark
	return nil
}

func (l *progressLedger) publish(dir, now string, snapshots map[string]*store.ProgressSnapshot) error {
	used := map[string]bool{}
	for id, c := range l.files {
		if _, ok := snapshots[id]; !ok {
			if err := os.Remove(filepath.Join(dir, c.entry.File)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			delete(l.files, id)
		} else {
			used[strings.ToLower(c.entry.File)] = true
		}
	}
	ids := make([]string, 0, len(snapshots))
	for id := range snapshots {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	entries := make([]progressEntry, 0, len(ids))
	for _, id := range ids {
		cached, ok := l.files[id]
		if p := snapshots[id]; p != nil {
			hash, err := progressHash(p)
			if err != nil {
				return err
			}
			if !ok || cached.hash != hash {
				file := cached.entry.File
				if !ok {
					file = progressFilename(id)
					if used[strings.ToLower(file)] {
						file = progressEncoded(id)
					}
					used[strings.ToLower(file)] = true
				}
				doc := progressDocument{1, now, *p}
				data, err := json.Marshal(doc)
				if err != nil {
					return err
				}
				if err := atomicProgress(filepath.Join(dir, file), data); err != nil {
					return err
				}
				cached = progressCache{doc.entry(file), hash}
				l.files[id] = cached
			}
		}
		entries = append(entries, cached.entry)
	}
	hash, err := progressHash(entries)
	if err != nil {
		return err
	}
	if hash == l.indexHash {
		return nil
	}
	data, err := json.Marshal(progressIndex{1, now, entries})
	if err != nil {
		return err
	}
	if err := atomicProgress(filepath.Join(dir, "index.json"), data); err != nil {
		return err
	}
	l.indexHash = hash
	return nil
}
