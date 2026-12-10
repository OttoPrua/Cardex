package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func TestRouteCommandsDoNotAlterDatabaseOrWAL(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "objective")
	mustHome(t, home, "card", "add", "--id", "work", "--objective", "o1", "--title", "work")
	db := openBriefDB(t, home)
	ch := model.Channel{ID: "sample", Runner: model.RunnerFake, Tier: model.TierT2, Redline: .1, Health: model.HealthOK}
	if err := db.CreateChannel(t.Context(), &ch); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	c, err := quota.SaveMappingConfirmation(home, ch, "codex", now)
	if err != nil {
		t.Fatal(err)
	}
	hold := quota.RedlineHold{Key: c.Key, Fingerprint: c.Fingerprint, Provider: c.Provider, Redline: .1, Floor: .05, ResetAt: now.Add(time.Hour)}
	if err := quota.SaveRedlineHold(home, hold); err != nil {
		t.Fatal(err)
	}
	type fileState struct {
		bytes []byte
		mtime time.Time
	}
	read := func(name string) fileState {
		t.Helper()
		path := filepath.Join(home, name)
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			return fileState{}
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return fileState{b, info.ModTime()}
	}
	check := func(live bool) {
		database, wal := read("cardex.db"), read("cardex.db-wal")
		if (len(wal.bytes) != 0) != live {
			t.Fatalf("unexpected WAL: live=%v length=%d", live, len(wal.bytes))
		}
		explanation := mustHome(t, home, "route", "explain", "work", "--json")
		var result routeExplanation
		if err := json.Unmarshal([]byte(explanation), &result); err != nil || len(result.Current) != 1 ||
			result.Current[0].Mapping != "confirmed" || result.Current[0].HoldUntil == nil {
			t.Fatalf("unexpected explain output: %s (%v)", explanation, err)
		}
		mustHome(t, home, "route", "simulate", "work", "--policy", "soft", "--json")
		mustHome(t, home, "route", "shadow-report", "--json")
		for name, before := range map[string]fileState{"cardex.db": database, "cardex.db-wal": wal} {
			after := read(name)
			if !before.mtime.Equal(after.mtime) || !bytes.Equal(before.bytes, after.bytes) {
				t.Fatalf("%s changed (live=%v)", name, live)
			}
		}
	}
	check(true)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	check(false)
}
