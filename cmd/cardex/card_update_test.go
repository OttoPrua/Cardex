package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestCardUpdateNeedsInputChannelModelAcceptance(t *testing.T) {
	home := t.TempDir()
	repo := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", repo, "--test-cmd", "true")
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "update cards", "--mode", "manual")
	mustHome(t, home, "card", "add", "--id", "c-need", "--objective", "o1", "--title", "needs pin", "--status", "needs_input",
		"--channel", "old-ch", "--model", "old-model", "--acceptance", "go test ./old")

	raw := mustHome(t, home, "--json", "card", "update", "c-need",
		"--channel", "new-ch", "--model", "new-model",
		"--acceptance", "go test ./one", "--acceptance", "go test ./two")
	var card model.Card
	if err := json.Unmarshal([]byte(raw), &card); err != nil {
		t.Fatal(err)
	}
	if card.Channel != "new-ch" || card.Model != "new-model" {
		t.Fatalf("updated pin %+v", card)
	}
	if !slices.Equal(card.Acceptance, []string{"go test ./one", "go test ./two"}) {
		t.Fatalf("updated acceptance %+v", card.Acceptance)
	}
	if card.Status != model.CardNeedsInput {
		t.Fatalf("status %s", card.Status)
	}

	withDB(t, home, func(db *store.Store) {
		got, err := db.GetCard(t.Context(), "c-need")
		if err != nil {
			t.Fatal(err)
		}
		if got.Channel != "new-ch" || got.Model != "new-model" {
			t.Fatalf("persisted pin %+v", got)
		}
		if got.ManualChannel != "new-ch" || got.ManualModel != "new-model" {
			t.Fatalf("manual pin %+v", got)
		}
		if !slices.Equal(got.Acceptance, []string{"go test ./one", "go test ./two"}) {
			t.Fatalf("persisted acceptance %+v", got.Acceptance)
		}
		events, err := db.ListEvents(t.Context(), "card:c-need")
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, event := range events {
			if event.Type == "card_updated" {
				found = true
				break
			}
		}
		if !found {
			t.Fatal("missing card_updated event")
		}
	})
}

func TestCardUpdateClearPin(t *testing.T) {
	home := t.TempDir()
	repo := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", repo, "--test-cmd", "true")
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "clear pin", "--mode", "manual")
	mustHome(t, home, "card", "add", "--id", "c-pin", "--objective", "o1", "--title", "pinned", "--status", "needs_input",
		"--channel", "pin-ch", "--model", "pin-model")

	raw := mustHome(t, home, "--json", "card", "update", "c-pin", "--clear-pin")
	var card model.Card
	if err := json.Unmarshal([]byte(raw), &card); err != nil {
		t.Fatal(err)
	}
	if card.Channel != "" || card.Model != "" {
		t.Fatalf("cleared pin %+v", card)
	}
	withDB(t, home, func(db *store.Store) {
		got, err := db.GetCard(t.Context(), "c-pin")
		if err != nil {
			t.Fatal(err)
		}
		if got.Channel != "" || got.Model != "" || got.ManualChannel != "" || got.ManualModel != "" {
			t.Fatalf("persisted clear %+v", got)
		}
	})
}

func TestCardUpdateRefusesRunning(t *testing.T) {
	home := t.TempDir()
	repo := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", repo, "--test-cmd", "true")
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "refuse running", "--mode", "manual")
	mustHome(t, home, "card", "add", "--id", "c-run", "--objective", "o1", "--title", "running", "--status", "running",
		"--channel", "keep-ch", "--model", "keep-model")

	code, out, errb := callCLI(t, []string{"--home", home, "card", "update", "c-run", "--channel", "other-ch"})
	if code == 0 {
		t.Fatalf("running card update succeeded\nstdout:\n%s\nstderr:\n%s", out, errb)
	}
	if !strings.Contains(errb, "running") {
		t.Fatalf("refusal missing status\nstderr:\n%s", errb)
	}
	withDB(t, home, func(db *store.Store) {
		got, err := db.GetCard(t.Context(), "c-run")
		if err != nil {
			t.Fatal(err)
		}
		if got.Channel != "keep-ch" || got.Model != "keep-model" || got.Status != model.CardRunning {
			t.Fatalf("running card mutated %+v", got)
		}
	})
}

func TestObjectiveSetChannelModel(t *testing.T) {
	home := t.TempDir()
	repo := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", repo, "--test-cmd", "true")
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "pin objective", "--mode", "manual",
		"--channel", "old-ch", "--model", "old-model")

	raw := mustHome(t, home, "--json", "objective", "set", "--id", "o1", "--channel", "new-ch", "--model", "new-model")
	var obj model.Objective
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		t.Fatal(err)
	}
	if obj.Channel != "new-ch" || obj.Model != "new-model" {
		t.Fatalf("updated objective %+v", obj)
	}
	if obj.Mode != model.ModeManual {
		t.Fatalf("mode changed %s", obj.Mode)
	}

	mustHome(t, home, "objective", "set", "--id", "o1", "--clear-pin")
	withDB(t, home, func(db *store.Store) {
		got, err := db.GetObjective(t.Context(), "o1")
		if err != nil {
			t.Fatal(err)
		}
		if got.Channel != "" || got.Model != "" {
			t.Fatalf("cleared objective pin %+v", got)
		}
	})
}

func TestCardUpdateHelpListsFlags(t *testing.T) {
	_, group, _ := callCLI(t, []string{"card", "--help"})
	for _, needle := range []string{"update", "--channel", "--model", "--clear-pin", "--acceptance", "--clear-acceptance"} {
		if !strings.Contains(group, needle) {
			t.Fatalf("card help missing %q\n%s", needle, group)
		}
	}
}
